package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
)

type stalledModelsVendor struct {
	fakeVendor
	started chan struct{}
	release chan struct{}
	onRead  func()
}

func (v *stalledModelsVendor) ConsoleModels() []core.ConsoleModel {
	if v.onRead != nil {
		v.onRead()
	}
	return nil
}

func (v *stalledModelsVendor) StaticModels(ctx context.Context) ([]pluginapi.ModelInfo, error) {
	close(v.started)
	select {
	case <-v.release:
		return []pluginapi.ModelInfo{{ID: "fresh"}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestModelListReturnsCachedStateWhileProbeRuns(t *testing.T) {
	deps := newStubDeps(t)
	vendor := &stalledModelsVendor{
		fakeVendor: fakeVendor{Meta: core.Meta{VendorID: "workbuddycn", VendorName: "WB", VendorRegion: "cn"}},
		started:    make(chan struct{}),
		release:    make(chan struct{}),
	}
	if err := deps.registry.Register(vendor); err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() { close(vendor.release) })
	t.Cleanup(func() {
		release()
		if !deps.manager.WaitProbes(time.Second) {
			t.Error("probe did not stop")
		}
		deps.store.Flush()
	})
	t.Cleanup(func() { hostbridge.Configure(nil) })
	hostbridge.Configure(func(_ string, method string, _ any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostAuthList:
			return json.Marshal([]core.HostAuth{{
				Name:      "workbuddycn-test.json",
				AuthIndex: "auth-1",
				Provider:  core.ProviderKey,
			}})
		case pluginabi.MethodHostAuthGet:
			return json.Marshal(pluginapi.HostAuthGetResponse{
				AuthIndex: "auth-1",
				JSON:      json.RawMessage(`{"vendor":"workbuddycn"}`),
			})
		default:
			return nil, fmt.Errorf("unexpected host method %q", method)
		}
	})

	service := newServiceWithDeps(t, deps)
	response := make(chan pluginapi.ManagementResponse, 1)
	go func() {
		response <- service.handleModelsList(pluginapi.ManagementRequest{})
	}()

	select {
	case <-vendor.started:
	case <-time.After(time.Second):
		t.Fatal("model probe did not start")
	}

	select {
	case result := <-response:
		var payload struct {
			Models        []json.RawMessage `json:"models"`
			PendingProbes int               `json:"pending_probes"`
		}
		if err := json.Unmarshal(result.Body, &payload); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if result.StatusCode != 200 || len(payload.Models) != 0 || payload.PendingProbes != 1 {
			t.Fatalf("response = status %d, models %d, pending %d; want immediate empty list with one pending probe",
				result.StatusCode, len(payload.Models), payload.PendingProbes)
		}
	case <-time.After(time.Second):
		t.Fatal("model-list request waited for a stalled upstream probe")
	}

	// 让探测恰在列表读取旧缓存之后、组装响应之前完成。旧列表不能让前端停止轮询。
	vendor.onRead = func() {
		release()
		if !deps.manager.WaitProbes(time.Second) {
			t.Fatal("probe did not finish during model list read")
		}
	}
	during := service.handleModelsList(pluginapi.ManagementRequest{})
	var snapshot struct {
		Models  []consoleModel `json:"models"`
		Pending int            `json:"pending_probes"`
	}
	if err := json.Unmarshal(during.Body, &snapshot); err != nil || during.StatusCode != 200 ||
		(snapshot.Pending != 1 && (len(snapshot.Models) != 1 || snapshot.Models[0].ID != "fresh")) {
		t.Errorf("incomplete response without a pending probe: %s, err=%v", during.Body, err)
	}
	vendor.onRead = nil
	final := service.handleModelsList(pluginapi.ManagementRequest{})
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(final.Body, &payload); err != nil || final.StatusCode != 200 {
		t.Fatalf("final response: %s, err=%v", final.Body, err)
	}
	if _, present := payload["pending_probes"]; present {
		t.Fatalf("completed response must omit pending_probes: %s", final.Body)
	}
	var models []consoleModel
	if err := json.Unmarshal(payload["models"], &models); err != nil || len(models) != 1 || models[0].ID != "fresh" {
		t.Fatalf("completed response missing fresh model: %s, err=%v", final.Body, err)
	}
}
