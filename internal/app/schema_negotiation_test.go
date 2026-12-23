package app

// 契约版本协商与能力声明的一致性回归。
//
// 背景：宿主侧的校验是「插件声明的 schema_version > 宿主支持的版本就拒绝加载」。
// CPA 8.0.0 是 6，8.1.0 是 10；同一份插件要跨版本分发，必须按宿主降级，
// 不能无条件报最新。这组用例锁住协商规则，以及「声明的能力都有对应方法」。

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/cpasdk/pluginapi"
)

// TestNegotiatedSchemaVersion 覆盖降级、封顶与字段缺失三种情形。
func TestNegotiatedSchemaVersion(t *testing.T) {
	cases := []struct {
		name string
		host uint32
		want uint32
	}{
		{"宿主字段缺失按最初契约", 0, 1},
		{"最初契约 1", 1, 1},
		{"老宿主 6", 6, 6},
		{"中间版本 8", 8, 8},
		{"宿主 10", 10, 10},
		{"CPA v8.1.8 契约 11", 11, 11},
		{"CPA v8.1.27 契约 13", 13, 13},
		{"宿主 99 封顶到 13", 99, 13},
		{"与当前契约相同", pluginabi.SchemaVersion, pluginabi.SchemaVersion},
		{"比插件新也不超过插件支持的上限", pluginabi.SchemaVersion + 5, pluginabi.SchemaVersion},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := negotiatedSchemaVersion(testCase.host); got != testCase.want {
				t.Fatalf("negotiatedSchemaVersion(%d) = %d, want %d", testCase.host, got, testCase.want)
			}
		})
	}
}

// TestHostSchemaFromRegisterRequest 确认注册请求里的版本被读出来。
func TestHostSchemaFromRegisterRequest(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		want uint32
	}{
		{"nil", nil, 0},
		{"empty object", []byte(`{}`), 0},
		{"garbage", []byte(`not-json`), 0},
		{"version 7", []byte(`{"config_yaml":"","schema_version":7}`), 7},
		{"version 10", []byte(`{"config_yaml":"","schema_version":10}`), 10},
		{"version 11", []byte(`{"config_yaml":"","schema_version":11}`), 11},
		{"version 99", []byte(`{"config_yaml":"","schema_version":99}`), 99},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hostSchemaFrom(tc.raw); got != tc.want {
				t.Fatalf("hostSchemaFrom(%q) = %d, want %d", string(tc.raw), got, tc.want)
			}
		})
	}
}

// TestRegistrationNegotiatesDown 注册响应必须跟着宿主走，不能写死最新版本。
func TestRegistrationNegotiatesDown(t *testing.T) {
	a, errNew := New(Options{Version: "test"})
	if errNew != nil {
		t.Fatalf("new app: %v", errNew)
	}
	cases := []struct {
		host uint32
		want uint32
	}{
		{0, 1},
		{1, 1},
		{6, 6},
		{8, 8},
		{10, 10},
		{11, 11},
		{13, 13},
		{99, 13},
	}
	for _, tc := range cases {
		a.hostSchema.Store(tc.host)
		if got := a.Registration().SchemaVersion; got != tc.want {
			t.Fatalf("host %d: schema_version = %d, want %d", tc.host, got, tc.want)
		}
	}
}

// TestSDKSchema11Contract 守卫上游 v0.1.76~v0.1.77 同步的 SDK 常量与能力字段。
func TestSDKSchema11Contract(t *testing.T) {
	if pluginabi.SchemaVersion != 13 {
		t.Fatalf("pluginabi.SchemaVersion = %d, want 13", pluginabi.SchemaVersion)
	}
	if pluginabi.ABIVersion != 1 {
		t.Fatalf("pluginabi.ABIVersion = %d, want 1", pluginabi.ABIVersion)
	}
	if pluginabi.SchemaVersionSchedulerPickCancel != 11 {
		t.Fatalf("SchemaVersionSchedulerPickCancel = %d, want 11", pluginabi.SchemaVersionSchedulerPickCancel)
	}
	if pluginabi.MethodSchedulerPickCancel != "scheduler.pick.cancel" {
		t.Fatalf("MethodSchedulerPickCancel = %q, want %q", pluginabi.MethodSchedulerPickCancel, "scheduler.pick.cancel")
	}
	if pluginabi.MethodHostContextDone != "host.context.done" {
		t.Fatalf("MethodHostContextDone = %q, want %q", pluginabi.MethodHostContextDone, "host.context.done")
	}
	if pluginabi.MethodHostContextWait != "host.context.wait" {
		t.Fatalf("MethodHostContextWait = %q, want %q", pluginabi.MethodHostContextWait, "host.context.wait")
	}

	// 仅验证 SDK Capabilities 字段存在性与值保存，不传给生产注册。
	caps := pluginapi.Capabilities{
		SchedulerPickCancel:   true,
		ExecutorAuthProviders: []string{"freetier"},
	}
	if !caps.SchedulerPickCancel {
		t.Fatal("SDK Capabilities.SchedulerPickCancel did not preserve true")
	}
	if !slices.Equal(caps.ExecutorAuthProviders, []string{"freetier"}) {
		t.Fatalf("SDK Capabilities.ExecutorAuthProviders = %v, want [freetier]", caps.ExecutorAuthProviders)
	}
}

// TestSDKSchema11WireContracts 验证新增调度取消与宿主上下文 DTO 的 JSON 线格式。
func TestSDKSchema11WireContracts(t *testing.T) {
	for _, reason := range []string{"canceled", "deadline_exceeded", "done"} {
		in := pluginapi.SchedulerPickCancelRequest{
			SelectionID: "s1",
			Reason:      reason,
		}
		raw, errMarshal := json.Marshal(in)
		if errMarshal != nil {
			t.Fatalf("marshal SchedulerPickCancelRequest(%s): %v", reason, errMarshal)
		}
		var obj map[string]any
		if errObj := json.Unmarshal(raw, &obj); errObj != nil {
			t.Fatalf("unmarshal object: %v", errObj)
		}
		if obj["selection_id"] != "s1" || obj["reason"] != reason {
			t.Fatalf("unexpected cancel JSON keys: %s", raw)
		}
		var out pluginapi.SchedulerPickCancelRequest
		if errUnmarshal := json.Unmarshal(raw, &out); errUnmarshal != nil {
			t.Fatalf("unmarshal SchedulerPickCancelRequest: %v", errUnmarshal)
		}
		if !reflect.DeepEqual(out, in) {
			t.Fatalf("roundtrip mismatch: got %+v, want %+v", out, in)
		}
	}

	doneReq := pluginapi.HostContextDoneRequest{HostCallbackID: "cb1"}
	doneReqRaw, errMarshal := json.Marshal(doneReq)
	if errMarshal != nil {
		t.Fatalf("marshal HostContextDoneRequest: %v", errMarshal)
	}
	var doneReqMap map[string]any
	if errUnmarshal := json.Unmarshal(doneReqRaw, &doneReqMap); errUnmarshal != nil {
		t.Fatalf("unmarshal HostContextDoneRequest map: %v", errUnmarshal)
	}
	if doneReqMap["host_callback_id"] != "cb1" {
		t.Fatalf("unexpected HostContextDoneRequest JSON: %s", doneReqRaw)
	}
	var doneReqOut pluginapi.HostContextDoneRequest
	if errUnmarshal := json.Unmarshal(doneReqRaw, &doneReqOut); errUnmarshal != nil || doneReqOut != doneReq {
		t.Fatalf("HostContextDoneRequest roundtrip = %+v, err=%v", doneReqOut, errUnmarshal)
	}

	waitReq := pluginapi.HostContextWaitRequest{HostCallbackID: "cb1", TimeoutMS: 25}
	waitReqRaw, errMarshal := json.Marshal(waitReq)
	if errMarshal != nil {
		t.Fatalf("marshal HostContextWaitRequest: %v", errMarshal)
	}
	var waitReqMap map[string]any
	if errUnmarshal := json.Unmarshal(waitReqRaw, &waitReqMap); errUnmarshal != nil {
		t.Fatalf("unmarshal HostContextWaitRequest map: %v", errUnmarshal)
	}
	if waitReqMap["host_callback_id"] != "cb1" || waitReqMap["timeout_ms"] != float64(25) {
		t.Fatalf("unexpected HostContextWaitRequest JSON: %s", waitReqRaw)
	}
	var waitReqOut pluginapi.HostContextWaitRequest
	if errUnmarshal := json.Unmarshal(waitReqRaw, &waitReqOut); errUnmarshal != nil || waitReqOut != waitReq {
		t.Fatalf("HostContextWaitRequest roundtrip = %+v, err=%v", waitReqOut, errUnmarshal)
	}

	waitZeroRaw, errMarshal := json.Marshal(pluginapi.HostContextWaitRequest{HostCallbackID: "cb1"})
	if errMarshal != nil {
		t.Fatalf("marshal zero TimeoutMS wait request: %v", errMarshal)
	}
	var waitZeroMap map[string]any
	if errUnmarshal := json.Unmarshal(waitZeroRaw, &waitZeroMap); errUnmarshal != nil {
		t.Fatalf("unmarshal zero wait request map: %v", errUnmarshal)
	}
	if _, exists := waitZeroMap["timeout_ms"]; exists {
		t.Fatalf("zero timeout_ms must be omitted: %s", waitZeroRaw)
	}

	doneResp := pluginapi.HostContextDoneResponse{Done: true, Reason: "canceled", Error: "context canceled"}
	doneRespRaw, errMarshal := json.Marshal(doneResp)
	if errMarshal != nil {
		t.Fatalf("marshal HostContextDoneResponse: %v", errMarshal)
	}
	var doneRespOut pluginapi.HostContextDoneResponse
	if errUnmarshal := json.Unmarshal(doneRespRaw, &doneRespOut); errUnmarshal != nil || doneRespOut != doneResp {
		t.Fatalf("HostContextDoneResponse roundtrip = %+v, err=%v", doneRespOut, errUnmarshal)
	}

	for _, reason := range []string{"deadline_exceeded", "closed", "done"} {
		in := pluginapi.HostContextWaitResponse{Done: true, Reason: reason, Error: "err-" + reason}
		raw, errMarshal := json.Marshal(in)
		if errMarshal != nil {
			t.Fatalf("marshal HostContextWaitResponse(%s): %v", reason, errMarshal)
		}
		var obj map[string]any
		if errUnmarshal := json.Unmarshal(raw, &obj); errUnmarshal != nil {
			t.Fatalf("unmarshal HostContextWaitResponse map: %v", errUnmarshal)
		}
		if _, exists := obj["timed_out"]; exists {
			t.Fatalf("timed_out=false must be omitted: %s", raw)
		}
		var out pluginapi.HostContextWaitResponse
		if errUnmarshal := json.Unmarshal(raw, &out); errUnmarshal != nil || out != in {
			t.Fatalf("HostContextWaitResponse(%s) roundtrip = %+v, err=%v", reason, out, errUnmarshal)
		}
	}

	timedOutResp := pluginapi.HostContextWaitResponse{Done: false, TimedOut: true}
	timedOutRaw, errMarshal := json.Marshal(timedOutResp)
	if errMarshal != nil {
		t.Fatalf("marshal timed out HostContextWaitResponse: %v", errMarshal)
	}
	var timedOutMap map[string]any
	if errUnmarshal := json.Unmarshal(timedOutRaw, &timedOutMap); errUnmarshal != nil {
		t.Fatalf("unmarshal timed out map: %v", errUnmarshal)
	}
	if doneVal, ok := timedOutMap["done"].(bool); !ok || doneVal {
		t.Fatalf("expected \"done\":false in %s", timedOutRaw)
	}
	if timedOutVal, ok := timedOutMap["timed_out"].(bool); !ok || !timedOutVal {
		t.Fatalf("expected \"timed_out\":true in %s", timedOutRaw)
	}
	var timedOutOut pluginapi.HostContextWaitResponse
	if errUnmarshal := json.Unmarshal(timedOutRaw, &timedOutOut); errUnmarshal != nil || timedOutOut != timedOutResp {
		t.Fatalf("timed out roundtrip = %+v, err=%v", timedOutOut, errUnmarshal)
	}
}

// TestSDKLocalExtensionsSurviveSync 守卫同步后 SDK 本地扩展（Claim、ManagementRequest.Context、标准库 JSON 严格解析）不丢失。
func TestSDKLocalExtensionsSurviveSync(t *testing.T) {
	// 1. QuotaFetchResponse.Claim / ClaimStatus
	withClaim := pluginapi.QuotaFetchResponse{
		Claim: &pluginapi.ClaimStatus{
			Available: 2,
			Claimable: 1,
			Error:     "probe failed",
		},
	}
	claimRaw, errMarshal := json.Marshal(withClaim)
	if errMarshal != nil {
		t.Fatalf("marshal QuotaFetchResponse: %v", errMarshal)
	}
	var claimMap map[string]any
	if errUnmarshal := json.Unmarshal(claimRaw, &claimMap); errUnmarshal != nil {
		t.Fatalf("unmarshal QuotaFetchResponse map: %v", errUnmarshal)
	}
	nested, ok := claimMap["claim"].(map[string]any)
	if !ok || nested["available"] != float64(2) || nested["claimable"] != float64(1) || nested["error"] != "probe failed" {
		t.Fatalf("unexpected claim JSON: %s", claimRaw)
	}
	var claimOut pluginapi.QuotaFetchResponse
	if errUnmarshal := json.Unmarshal(claimRaw, &claimOut); errUnmarshal != nil {
		t.Fatalf("unmarshal QuotaFetchResponse: %v", errUnmarshal)
	}
	if claimOut.Claim == nil || *claimOut.Claim != *withClaim.Claim {
		t.Fatalf("claim roundtrip mismatch: got %+v, want %+v", claimOut.Claim, withClaim.Claim)
	}

	emptyClaimRaw, errMarshal := json.Marshal(pluginapi.QuotaFetchResponse{})
	if errMarshal != nil {
		t.Fatalf("marshal empty QuotaFetchResponse: %v", errMarshal)
	}
	var emptyClaimMap map[string]any
	if errUnmarshal := json.Unmarshal(emptyClaimRaw, &emptyClaimMap); errUnmarshal != nil {
		t.Fatalf("unmarshal empty QuotaFetchResponse map: %v", errUnmarshal)
	}
	if _, exists := emptyClaimMap["claim"]; exists {
		t.Fatalf("nil Claim must be omitted: %s", emptyClaimRaw)
	}

	// 2. ManagementRequest.Context / RequestContext()
	if (pluginapi.ManagementRequest{}).RequestContext() == nil {
		t.Fatal("ManagementRequest{}.RequestContext() must not be nil")
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cancel()
	reqCanceled := pluginapi.ManagementRequest{Method: "GET", Path: "/test", Context: cancelCtx}
	if !errors.Is(reqCanceled.RequestContext().Err(), context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", reqCanceled.RequestContext().Err())
	}
	deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	t.Cleanup(cancelDeadline)
	reqDeadline := pluginapi.ManagementRequest{Method: "GET", Path: "/test", Context: deadlineCtx}
	if !errors.Is(reqDeadline.RequestContext().Err(), context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", reqDeadline.RequestContext().Err())
	}
	reqRaw, errMarshal := json.Marshal(reqCanceled)
	if errMarshal != nil {
		t.Fatalf("marshal ManagementRequest: %v", errMarshal)
	}
	var reqMap map[string]any
	if errUnmarshal := json.Unmarshal(reqRaw, &reqMap); errUnmarshal != nil {
		t.Fatalf("unmarshal ManagementRequest map: %v", errUnmarshal)
	}
	if _, okUpper := reqMap["Context"]; okUpper {
		t.Fatalf("ManagementRequest JSON must omit Context: %s", reqRaw)
	}
	if _, okLower := reqMap["context"]; okLower {
		t.Fatalf("ManagementRequest JSON must omit context: %s", reqRaw)
	}

	// 3. SchedulerPickResponse.UnmarshalJSON / exclude_candidates 严格解析
	var respNull pluginapi.SchedulerPickResponse
	if err := json.Unmarshal([]byte(`{"exclude_candidates":null}`), &respNull); err != nil {
		t.Fatalf("unmarshal null exclude_candidates: %v", err)
	}
	if respNull.ExcludeCandidates != nil {
		t.Fatalf("expected nil ExcludeCandidates for null, got %#v", respNull.ExcludeCandidates)
	}

	var respEmpty pluginapi.SchedulerPickResponse
	if err := json.Unmarshal([]byte(`{"exclude_candidates":[]}`), &respEmpty); err != nil {
		t.Fatalf("unmarshal empty exclude_candidates: %v", err)
	}
	if respEmpty.ExcludeCandidates == nil || len(respEmpty.ExcludeCandidates) != 0 {
		t.Fatalf("expected empty slice ExcludeCandidates, got %#v", respEmpty.ExcludeCandidates)
	}

	var respList pluginapi.SchedulerPickResponse
	if err := json.Unmarshal([]byte(`{"exclude_candidates":["a","b"]}`), &respList); err != nil {
		t.Fatalf("unmarshal list exclude_candidates: %v", err)
	}
	if !slices.Equal(respList.ExcludeCandidates, []string{"a", "b"}) {
		t.Fatalf("ExcludeCandidates = %v, want [a b]", respList.ExcludeCandidates)
	}

	for _, bad := range []string{
		`{"exclude_candidates":"not-array"}`,
		`{"exclude_candidates":{"a":1}}`,
		`{"exclude_candidates":[1,2]}`,
		`{"exclude_candidates":[`,
	} {
		var respBad pluginapi.SchedulerPickResponse
		if err := json.Unmarshal([]byte(bad), &respBad); err == nil {
			t.Fatalf("expected error for %s, got nil (%+v)", bad, respBad)
		}
	}

	var respPriority pluginapi.SchedulerPickResponse
	if err := json.Unmarshal([]byte(`{"AuthID":"go-id","auth_id":"snake-id","ExcludeCandidates":["go1"],"exclude_candidates":["snake1"]}`), &respPriority); err != nil {
		t.Fatalf("unmarshal priority case: %v", err)
	}
	if respPriority.AuthID != "go-id" {
		t.Fatalf("AuthID priority = %q, want %q", respPriority.AuthID, "go-id")
	}
	if !slices.Equal(respPriority.ExcludeCandidates, []string{"go1"}) {
		t.Fatalf("ExcludeCandidates priority = %v, want [go1]", respPriority.ExcludeCandidates)
	}
}

// TestRegistrationKeepsSelfManagedCredentials 锁住插件继续自管凭证、不参与 Home 凭证分发、不声明调度能力、保留本地身份。
func TestRegistrationKeepsSelfManagedCredentials(t *testing.T) {
	a, errNew := New(Options{Version: "v0.1.77.1"})
	if errNew != nil {
		t.Fatalf("new app: %v", errNew)
	}
	reg := a.Registration()
	if len(reg.Capabilities.ExecutorAuthProviders) != 0 {
		t.Fatalf("ExecutorAuthProviders must be empty, got %v", reg.Capabilities.ExecutorAuthProviders)
	}
	if !reg.Capabilities.ResponseBeforeTranslator ||
		!reg.Capabilities.ModelProvider ||
		!reg.Capabilities.AuthProvider ||
		!reg.Capabilities.Executor ||
		!reg.Capabilities.QuotaProvider ||
		!reg.Capabilities.ManagementAPI {
		t.Fatalf("unexpected base capabilities: %+v", reg.Capabilities)
	}
	if reg.Capabilities.ExecutorModelScope != string(pluginapi.ExecutorModelScopeOAuth) {
		t.Fatalf("ExecutorModelScope = %q, want %q", reg.Capabilities.ExecutorModelScope, pluginapi.ExecutorModelScopeOAuth)
	}
	if !slices.Equal(reg.Capabilities.ExecutorInputFormats, []string{formatChatCompletions}) {
		t.Fatalf("ExecutorInputFormats = %v, want [%s]", reg.Capabilities.ExecutorInputFormats, formatChatCompletions)
	}
	if !slices.Equal(reg.Capabilities.ExecutorOutputFormats, []string{formatChatCompletions}) {
		t.Fatalf("ExecutorOutputFormats = %v, want [%s]", reg.Capabilities.ExecutorOutputFormats, formatChatCompletions)
	}
	if reg.Metadata.Name != "Zhenghe FreeLLM 2API" {
		t.Fatalf("Metadata.Name = %q, want %q", reg.Metadata.Name, "Zhenghe FreeLLM 2API")
	}
	if reg.Metadata.Author != "970196899" {
		t.Fatalf("Metadata.Author = %q, want %q", reg.Metadata.Author, "970196899")
	}
	if reg.Metadata.GitHubRepository != "https://github.com/970196899/CLIProxyAPI-zhenghefreellm2api-plugin" {
		t.Fatalf("Metadata.GitHubRepository = %q", reg.Metadata.GitHubRepository)
	}
	if reg.Metadata.Version != "v0.1.77.1" {
		t.Fatalf("Metadata.Version = %q, want %q", reg.Metadata.Version, "v0.1.77.1")
	}
	if len(reg.Metadata.ConfigFields) != 0 {
		t.Fatalf("ConfigFields must be empty, got %d", len(reg.Metadata.ConfigFields))
	}

	raw, errMarshal := json.Marshal(reg)
	if errMarshal != nil {
		t.Fatalf("marshal registration: %v", errMarshal)
	}
	var top map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(raw, &top); errUnmarshal != nil {
		t.Fatalf("unmarshal top: %v", errUnmarshal)
	}
	var capsObj map[string]any
	if errUnmarshal := json.Unmarshal(top["capabilities"], &capsObj); errUnmarshal != nil {
		t.Fatalf("unmarshal capabilities: %v", errUnmarshal)
	}
	for _, forbidden := range []string{
		"executor_auth_providers",
		"scheduler",
		"scheduler_across_priorities",
		"scheduler_pick_cancel",
		"scheduler_continuity",
	} {
		if _, exists := capsObj[forbidden]; exists {
			t.Fatalf("capabilities JSON must omit %q: %s", forbidden, top["capabilities"])
		}
	}
	if strings.Contains(string(raw), "config_fields") {
		t.Fatalf("registration must not contain config_fields: %s", raw)
	}
}

// TestSchedulerMethodsRemainUndeclared 确认未实现的调度方法全部返回 unknown_method 信封。
func TestSchedulerMethodsRemainUndeclared(t *testing.T) {
	a, errNew := New(Options{Version: "test"})
	if errNew != nil {
		t.Fatalf("new app: %v", errNew)
	}
	for _, method := range []string{"scheduler.pick", "scheduler.pick.cancel", "scheduler.continuity"} {
		raw, errHandle := a.HandleMethod(method, nil)
		if errHandle != nil {
			t.Fatalf("%s returned Go error: %v", method, errHandle)
		}
		var env pluginabi.Envelope
		if errUnmarshal := json.Unmarshal(raw, &env); errUnmarshal != nil {
			t.Fatalf("%s returned invalid envelope: %v (%s)", method, errUnmarshal, raw)
		}
		if env.OK || env.Error == nil || env.Error.Code != "unknown_method" {
			t.Fatalf("%s envelope = %s, want ok=false error.code=unknown_method", method, raw)
		}
	}
}

// TestDeclaredCapabilitiesHaveHandlers 声明的每项能力都要有对应方法。
//
// 反过来的错误更常见：能力声明了但方法没接（宿主调过来直接 unknown_method，
// 表现为「功能在面板上出现但一点就报错」）。这里只查方法存在，不查业务结果。
func TestDeclaredCapabilitiesHaveHandlers(t *testing.T) {
	a, errNew := New(Options{Version: "test"})
	if errNew != nil {
		t.Fatalf("new app: %v", errNew)
	}
	caps := a.Registration().Capabilities
	required := map[string]bool{}
	if caps.ModelProvider {
		required[pluginabi.MethodModelStatic] = true
	}
	if caps.AuthProvider {
		required[pluginabi.MethodAuthIdentifier] = true
	}
	if caps.Executor {
		required[pluginabi.MethodExecutorExecute] = true
	}
	if caps.QuotaProvider {
		required[pluginabi.MethodQuotaIdentifier] = true
	}
	if caps.ManagementAPI {
		required[pluginabi.MethodManagementRegister] = true
	}
	if caps.ResponseBeforeTranslator {
		required[pluginabi.MethodResponseNormalizeBefore] = true
	}
	if len(required) == 0 {
		t.Fatal("registration declares no capabilities at all")
	}
	for method := range required {
		raw, errCall := a.HandleMethod(method, nil)
		if errCall != nil {
			// 业务错误可以接受（缺凭证、缺参数），只要不是「方法不存在」。
			if strings.Contains(errCall.Error(), "unknown method") {
				t.Fatalf("%s declared but not handled: %v", method, errCall)
			}
			continue
		}
		var env struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if errUnmarshal := json.Unmarshal(raw, &env); errUnmarshal != nil {
			t.Fatalf("%s returned non-JSON: %v (%s)", method, errUnmarshal, raw)
		}
		if !env.OK && strings.Contains(env.Error, "unknown method") {
			t.Fatalf("%s declared but not handled: %s", method, raw)
		}
	}
}

// TestRegistrationHasNoConfigFields 锁住「宿主插件设置页不再渲染配置表单」的决定。
//
// 这些键（enabled_realms / state_dir / 各家 base_url 等）仍然从 config.yaml 读取，
// 只是不再由插件声明成表单字段——控制台和 YAML 才是配置入口，插件页那份表单没人用。
func TestRegistrationHasNoConfigFields(t *testing.T) {
	a, errNew := New(Options{Version: "test"})
	if errNew != nil {
		t.Fatalf("new app: %v", errNew)
	}
	raw, errMarshal := json.Marshal(a.Registration())
	if errMarshal != nil {
		t.Fatalf("marshal registration: %v", errMarshal)
	}
	if strings.Contains(string(raw), "config_fields") {
		t.Fatalf("registration must not declare config fields: %s", raw)
	}
}
