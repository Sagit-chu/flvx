package contract_test

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestForwardBindTunnelChangeContract(t *testing.T) {
	const secret = "contract-jwt-secret"
	router, repo := setupContractRouter(t, secret)
	token := mustAdminToken(t, secret)
	now := time.Now().UnixMilli()
	source, node := seedTunnelDeleteTunnelWithNode(t, repo, now, "source", "old-node", "21000-21010")
	target, _ := seedTunnelDeleteTunnelWithNode(t, repo, now, "target", "new-node", "21000-21010")
	id, err := repo.CreateForwardTx(1, "admin", "bound", source, "192.0.2.9:443", "fifo", now, 0,
		[]int64{node}, 21001, "192.0.2.1", nil, 0, 0, nil, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	// A tunnel change without an IP selection must retain the exact binding,
	// including on the batch and delete-with-replacement paths.
	server := httptest.NewServer(router)
	defer server.Close()
	stopOld := startMockNodeSession(t, server.URL, "old-node-secret")
	defer stopOld()
	stopNew := startMockNodeSessionWithCommandRecorder(t, server.URL, "new-node-secret", func(kind string, data json.RawMessage) (bool, string) {
		if kind == "UpdateService" || kind == "AddService" {
			if strings.Count(string(data), "192.0.2.1:21001") != 2 {
				t.Errorf("unexpected binding on target: %s", data)
			}
			return true, "bind: cannot assign requested address"
		}
		return false, ""
	})
	defer stopNew()
	for _, change := range []struct {
		path string
		body map[string]interface{}
	}{
		{"/api/v1/forward/update", map[string]interface{}{"id": id, "tunnelId": target}},
		{"/api/v1/forward/batch-change-tunnel", map[string]interface{}{"forwardIds": []int64{id}, "targetTunnelId": target}},
		{"/api/v1/tunnel/delete-with-forwards", map[string]interface{}{"id": source, "action": "replace", "targetTunnelId": target}},
	} {
		out := requestContractEnvelope(t, router, token, change.path, change.body)
		if !strings.Contains(out.Msg, "监听IP") && !strings.Contains(fmt.Sprint(out.Data), "监听IP") {
			t.Fatalf("%s did not report the rejected binding: %+v", change.path, out)
		}
		saved, err := repo.GetForwardRecord(id)
		if err != nil || saved == nil || saved.TunnelID != source {
			t.Fatalf("%s lost original tunnel: %+v %v", change.path, saved, err)
		}
		ports, err := repo.ListForwardPorts(id)
		if err != nil || len(ports) != 1 || ports[0].NodeID != node || ports[0].Port != 21001 || ports[0].InIP != "192.0.2.1" {
			t.Fatalf("%s lost original binding: %v %v", change.path, ports, err)
		}
	}
}

func TestForwardBindEditContract(t *testing.T) {
	const secret = "contract-jwt-secret"
	router, repo := setupContractRouter(t, secret)
	token := mustAdminToken(t, secret)
	tunnelID, nodeID := seedTunnelDeleteTunnelWithNode(t, repo, time.Now().UnixMilli(), "bind-tunnel", "bind-node", "21000-21010")
	server := httptest.NewServer(router)
	defer server.Close()

	// Record both protocol addresses. No forwarding service is actually started.
	var mu sync.Mutex
	var commands []string
	var rejectRestore bool
	stop := startMockNodeSessionWithCommandRecorder(t, server.URL, "bind-node-secret", func(kind string, data json.RawMessage) (bool, string) {
		mu.Lock()
		defer mu.Unlock()
		switch kind {
		case "DeleteService", "PauseService":
			commands = append(commands, kind)
		case "UpdateService", "AddService":
			var services []struct{ Addr string }
			if err := json.Unmarshal(data, &services); err != nil || len(services) != 2 || services[0].Addr != services[1].Addr {
				t.Errorf("invalid service pair: %s", data)
				return true, "invalid services"
			}
			addr := services[0].Addr
			commands = append(commands, kind+" "+addr)
			switch addr {
			case "192.0.2.2:21002":
				return true, "bind: cannot assign requested address"
			case "192.0.2.3:21002":
				return true, "service already exists"
			case "192.0.2.4:21002":
				return true, "等待节点响应超时"
			case "192.0.2.5:21002":
				return true, "bind: address already in use"
			case "192.0.2.1:21001":
				return rejectRestore, "restore rejected"
			}
		}
		return false, ""
	})
	defer stop()
	waitNodeStatus(t, repo, nodeID, 1)
	checkCommands := func(want string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if got := strings.Join(commands, ", "); got != want {
			t.Fatalf("commands = %q, want %q", got, want)
		}
		commands = nil
	}
	checkList := func(bind, display string) {
		t.Helper()
		out := requestContractEnvelope(t, router, token, "/api/v1/forward/list", nil)
		rows := mustContractSlice(t, out.Data, "forward list")
		if len(rows) != 1 {
			t.Fatalf("expected one saved rule, got %v", rows)
		}
		row := rows[0].(map[string]interface{})
		if row["bindIp"] != bind || row["inIp"] != display || row["name"] != "bind-rule" || contractValueAsInt64(row["inPort"]) != 21001 {
			t.Fatalf("unexpected saved rule: %v", row)
		}
	}

	create := map[string]interface{}{"tunnelId": tunnelID, "name": "bind-rule", "remoteAddr": "192.0.2.9:443", "inPort": 21001, "inIp": "192.0.2.1"}
	if out := requestContractEnvelope(t, router, token, "/api/v1/forward/create", create); out.Code != 0 {
		t.Fatal(out.Msg)
	}
	id := mustLastInsertID(t, repo, "bind-rule")
	checkCommands("UpdateService 192.0.2.1:21001")
	checkList("192.0.2.1", "192.0.2.1:21001")

	// A transaction failure after reserving a new port must leave the original
	// rule and port untouched, without sending any service commands.
	if err := repo.DB().Exec(`CREATE TRIGGER reject_edit BEFORE UPDATE OF name ON forward
		WHEN NEW.name = 'reject-edit' BEGIN SELECT RAISE(ABORT, 'rejected edit'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if out := requestContractEnvelope(t, router, token, "/api/v1/forward/update", map[string]interface{}{
		"id": id, "name": "reject-edit", "inIp": "192.0.2.6", "inPort": 21002,
	}); out.Code == 0 || !strings.Contains(out.Msg, "rejected edit") {
		t.Fatalf("expected rejected edit, got %+v", out)
	}
	checkCommands("")
	checkList("192.0.2.1", "192.0.2.1:21001")

	for _, ip := range []string{"192.0.2.2", "192.0.2.3", "192.0.2.4", "192.0.2.5"} {
		out := requestContractEnvelope(t, router, token, "/api/v1/forward/update", map[string]interface{}{
			"id": id, "name": "failed-edit", "inIp": ip, "inPort": 21002,
		})
		if out.Code == 0 || !strings.Contains(out.Msg, "监听IP") || !strings.Contains(out.Msg, ip) {
			t.Fatalf("expected explicit bind error for %s, got %+v", ip, out)
		}
		checkCommands("UpdateService " + ip + ":21002, UpdateService 192.0.2.1:21001")
		checkList("192.0.2.1", "192.0.2.1:21001")
	}

	create["inIp"], create["inPort"] = "192.0.2.2", 21002
	if out := requestContractEnvelope(t, router, token, "/api/v1/forward/create", create); out.Code == 0 || !strings.Contains(out.Msg, "监听IP") {
		t.Fatalf("expected rejected create, got %+v", out)
	}
	checkCommands("UpdateService 192.0.2.2:21002")
	checkList("192.0.2.1", "192.0.2.1:21001")

	mu.Lock()
	rejectRestore = true
	mu.Unlock()
	out := requestContractEnvelope(t, router, token, "/api/v1/forward/update", map[string]interface{}{"id": id, "inIp": "192.0.2.2", "inPort": 21002})
	if out.Code == 0 || !strings.Contains(out.Msg, "恢复") || !strings.Contains(out.Msg, "restore rejected") {
		t.Fatalf("expected failed restore to be reported, got %+v", out)
	}
	checkCommands("UpdateService 192.0.2.2:21002, UpdateService 192.0.2.1:21001")
	checkList("192.0.2.1", "192.0.2.1:21001")

	for _, invalid := range []interface{}{nil, " ", false, "0.0.0.0", "::"} {
		if out := requestContractEnvelope(t, router, token, "/api/v1/forward/update", map[string]interface{}{"id": id, "inIp": invalid}); out.Code == 0 {
			t.Fatalf("unexpected clear with %v", invalid)
		}
	}
	checkCommands("")
	for _, edit := range []map[string]interface{}{{"id": id, "inIp": "2001:db8::1"}, {"id": id}} {
		if out := requestContractEnvelope(t, router, token, "/api/v1/forward/update", edit); out.Code != 0 {
			t.Fatal(out.Msg)
		}
		checkCommands("UpdateService [2001:db8::1]:21001")
		checkList("2001:db8::1", "[2001:db8::1]:21001")
	}
	if out := requestContractEnvelope(t, router, token, "/api/v1/forward/pause", map[string]interface{}{"id": id}); out.Code != 0 {
		t.Fatal(out.Msg)
	}
	checkCommands("PauseService, PauseService, PauseService")
	out = requestContractEnvelope(t, router, token, "/api/v1/forward/update", map[string]interface{}{"id": id, "inIp": "192.0.2.2", "inPort": 21002})
	if out.Code == 0 || !strings.Contains(out.Msg, "监听IP") {
		t.Fatalf("expected failed paused edit, got %+v", out)
	}
	checkCommands("UpdateService 192.0.2.2:21002, UpdateService [2001:db8::1]:21001, PauseService, PauseService, PauseService")
	checkList("2001:db8::1", "[2001:db8::1]:21001")
	if status := mustQueryInt(t, repo, "SELECT status FROM forward WHERE id = ?", id); status != 0 {
		t.Fatalf("paused rule status changed to %d", status)
	}
	if out := requestContractEnvelope(t, router, token, "/api/v1/forward/update", map[string]interface{}{"id": id, "inIp": ""}); out.Code != 0 {
		t.Fatal(out.Msg)
	}
	checkCommands("UpdateService [::]:21001, PauseService, PauseService, PauseService")
	checkList("", "10.0.0.1:21001")
}
