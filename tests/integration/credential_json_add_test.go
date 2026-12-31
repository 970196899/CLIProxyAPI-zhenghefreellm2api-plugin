package tests

// credential_json 添加通道：AutoClaw 国际版 token 对凭证（无 api_key 形态）
// 经 /accounts/add 的 credential_json 字段落盘，归属由服务端补齐。

import (
	"encoding/json"
	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWBIdentityRebind(t *testing.T) {
	h := installFakeHost(t)
	setupTestPlugin(t)
	const file = "workbuddycn-sample.json"
	path := filepath.Join(t.TempDir(), file)
	oldRaw := personalCredentialJSON("cn", "same")
	h.addAccount("idx", file, oldRaw)
	h.SetAuthFilePath("idx", path)
	v, _ := testApp.Registry().ByID("workbuddycn")
	r := v.(core.RenewalProvider).Renewals()
	old, _ := v.Parse([]byte(oldRaw), file)
	before := r.Bind(old)
	const replacement = `{"refreshToken":"replacement","uid":"same","custom":9007199254740993}`
	response := managementCallWithBody(t, "POST", "/accounts/add", map[string]any{"vendor": v.ID(), "credential_json": replacement, "label": "sample"})
	var result struct {
		OK bool `json:"ok"`
	}
	if json.Unmarshal(response.Body, &result) != nil || !result.OK {
		t.Fatalf("导入失败: %s", response.Body)
	}
	stored, ok := hostbridge.AuthJSON(t.Context(), testCallbackID, "idx")
	var doc map[string]json.RawMessage
	if !ok || json.Unmarshal(stored, &doc) != nil || string(doc["custom"]) != "9007199254740993" || string(doc["vendor"]) != `"workbuddycn"` {
		t.Error("导入字段丢失或精度损失")
	}
	if err := os.WriteFile(path, stored, 0600); err != nil {
		t.Fatal(err)
	}
	fresh, err := v.Parse(stored, file)
	if err != nil {
		t.Fatal(err)
	}
	current, ok := r.Current(fresh)
	if !ok || current.Ticket.Binding == before {
		t.Error("同 UID 重绑没有更新授权")
	}
	if _, ok := r.Current(old); ok {
		t.Error("重绑后仍能使用旧授权")
	}
	// 宿主迟到的解析回调不得重新推进绑定。
	_, _ = testApp.HandleMethod(pluginabi.MethodAuthParse, mustMarshal(pluginapi.AuthParseRequest{FileName: file, RawJSON: []byte(oldRaw), Path: path}))
	if _, ok := r.Current(fresh); !ok {
		t.Error("迟到解析覆盖了重绑")
	}
	h.setUpstream(func(_, _, _ string) fakeUpstreamResponse {
		return fakeUpstreamResponse{Status: 200, Body: `{"accessToken":"latest","refreshToken":"next"}`}
	})
	updated, err := r.Do(t.Context(), v, fresh, core.RenewalHost, func(core.RenewalResult) (core.SaveOutcome, error) {
		return core.SaveOutcome{Hot: core.SaveHandedOff}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	managementCallWithBody(t, "POST", "/accounts/enabled", map[string]any{"account_ids": []string{file}, "enabled": false})
	stored, _ = hostbridge.AuthJSON(t.Context(), testCallbackID, "idx")
	if json.Unmarshal(stored, &doc) != nil || string(doc["disabled"]) != "true" || string(doc["refreshToken"]) != `"next"` || string(doc["custom"]) != "9007199254740993" {
		t.Error("停用操作覆盖了已轮换的凭证或其他字段")
	}
	managementCallWithBody(t, "POST", "/accounts/delete", map[string]any{"account_ids": []string{file}})
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("授权文件未删除")
	}
	if _, ok := r.Current(updated.Credential); ok {
		t.Fatal("删除后仍持有授权")
	}
}

func TestAccountAddCredentialJSONAutoClawGlobal(t *testing.T) {
	setupTestPlugin(t)

	credential := map[string]any{
		"accessToken":  "at-test-123",
		"refreshToken": "rt-test-456",
		"region":       "global",
	}
	encoded, _ := json.Marshal(credential)

	response := managementCallWithBody(t, "POST", "/accounts/add", map[string]any{
		"vendor":          "autoclawglobal",
		"credential_json": string(encoded),
		"label":           "intl-test",
	})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("/accounts/add = %d: %s", response.StatusCode, response.Body)
	}
	var payload struct {
		OK      bool   `json:"ok"`
		AuthID  string `json:"auth_id"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if errUnmarshal := json.Unmarshal(response.Body, &payload); errUnmarshal != nil {
		t.Fatalf("decode response: %v (%s)", errUnmarshal, response.Body)
	}
	if !payload.OK {
		t.Fatalf("add failed: %s", response.Body)
	}
	if !strings.HasPrefix(payload.AuthID, "autoclawglobal-") {
		t.Fatalf("auth file name = %q, want autoclawglobal-*", payload.AuthID)
	}
}

func TestAccountAddCredentialJSONRejectsMalformed(t *testing.T) {
	setupTestPlugin(t)

	response := managementCallWithBody(t, "POST", "/accounts/add", map[string]any{
		"vendor":          "autoclawglobal",
		"credential_json": "not-an-object",
	})
	// 通道必须拒绝畸形 JSON（400 参数错误），而不是落盘一个坏文件。
	if response.StatusCode == http.StatusOK {
		var payload struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		_ = json.Unmarshal(response.Body, &payload)
		if payload.OK {
			t.Fatalf("malformed credential_json should not be accepted: %s", response.Body)
		}
		if !strings.Contains(string(response.Body), "JSON") {
			t.Fatalf("unexpected rejection reason: %s", response.Body)
		}
	}
}
