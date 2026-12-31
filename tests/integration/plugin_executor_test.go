package tests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"freetier2api-plugin/internal/core"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"freetier2api-plugin/internal/hostbridge"

	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/app"
	"freetier2api-plugin/internal/vendors/workbuddy"
)

type wbChatWire struct {
	status                                   int
	body                                     string
	doErr, readErr                           error
	cancelEmit, textCancel                   bool
	opened, reads, closed, emitted, finished int
	detail                                   *pluginabi.Error
	failure                                  string
}

func (wire *wbChatWire) execute(t *testing.T, stream bool) ([]byte, error) {
	t.Helper()
	h, _ := wbRenewalFixture(t, personalCredentialJSON("cn", "chat"))
	hostbridge.Configure(func(cb, method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostHTTPDoStream:
			wire.opened++
			if wire.opened > 1 {
				panic("自动重放")
			}
			if wire.doErr != nil {
				return nil, wire.doErr
			}
			status := wire.status
			if status == 0 {
				status = 200
			}
			return json.Marshal(map[string]any{"status_code": status, "stream_id": "up"})
		case pluginabi.MethodHostHTTPStreamRead:
			wire.reads++
			if wire.reads > 2 {
				panic("多余读取")
			}
			if wire.reads == 1 && wire.body != "" {
				return json.Marshal(map[string]any{"payload": []byte(wire.body)})
			}
			if wire.textCancel {
				return json.RawMessage(`{"error":"context canceled"}`), nil
			}
			if wire.readErr != nil {
				return nil, wire.readErr
			}
			return json.RawMessage(`{"done":true}`), nil
		case pluginabi.MethodHostHTTPStreamClose:
			wire.closed++
			return json.RawMessage(`{}`), nil
		case pluginabi.MethodHostStreamEmit:
			wire.emitted++
			if wire.emitted > 4 {
				panic("多余投递")
			}
			if wire.cancelEmit {
				return nil, errors.New("sink gone")
			}
			var req struct{ Payload []byte }
			if json.Unmarshal(mustMarshal(payload), &req) != nil || !json.Valid(req.Payload) || strings.Contains(string(req.Payload), "bad-frame") {
				t.Error("宿主收到错误数据帧")
			}
			return json.RawMessage(`{}`), nil
		case pluginabi.MethodHostStreamClose:
			wire.finished++
			var msg struct {
				Error  string           `json:"error"`
				Detail *pluginabi.Error `json:"error_detail"`
			}
			if err := json.Unmarshal(mustMarshal(payload), &msg); err != nil {
				t.Error(err)
			}
			wire.detail, wire.failure = msg.Detail, msg.Error
			return json.RawMessage(`{}`), nil
		}
		return h.call(cb, method, payload)
	})
	method := pluginabi.MethodExecutorExecute
	if stream {
		method = pluginabi.MethodExecutorExecuteStream
	}
	response, err := testApp.HandleMethod(method, mustMarshal(app.ExecutorRPCRequest{ExecutorRequest: pluginapi.ExecutorRequest{AuthID: "fixture-index", Model: "cn:glm-5.2", Format: app.FormatChatCompletions, Payload: []byte(`{"model":"cn:glm-5.2","messages":[]}`)}, StreamID: "down"}))
	synctest.Wait()
	wantClosed := 1
	if wire.doErr != nil {
		wantClosed = 0
	}
	if wire.opened != 1 || wire.closed != wantClosed || stream && wire.finished != 1 || !stream && (wire.finished != 0 || wire.emitted != 0) {
		t.Errorf("上游建立/关闭、下游投递/关闭=%d/%d/%d/%d", wire.opened, wire.closed, wire.emitted, wire.finished)
	}
	return response, err
}

func TestWBChatHostOutcome(t *testing.T) {
	const part = `data: {"choices":[{"delta":{"content":"part"}}]}` + "\n\n"
	const done = "data: [DONE]\n\n"
	for _, stream := range []bool{true, false} {
		for _, tc := range []struct {
			name, body string
			readErr    error
			ok         bool
			frames     int
		}{
			{"done", part + done, nil, true, 1},
			{"stop", `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`, nil, true, 1},
			{"length", `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"length"}]}`, nil, true, 1},
			{"tools", `data: {"choices":[{"message":{"tool_calls":[{"id":"t","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, nil, true, 1},
			{"empty", done, nil, false, 0}, {"eof", part, nil, false, 1}, {"read", part, io.ErrUnexpectedEOF, false, 1},
			{"abort", part + `data: {"choices":[{"finish_reason":"abort"}]}` + "\n\n" + done, nil, false, 1},
			{"code", `data: {"code":11102,"msg":"bad-frame"}` + "\n\n" + done, nil, false, 0},
			{"error", part + `data: {"error":{"message":"bad-frame"}}` + "\n\n" + done, nil, false, 1},
		} {
			t.Run(fmt.Sprintf("%t/%s", stream, tc.name), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					wire := wbChatWire{body: tc.body, readErr: tc.readErr}
					data, err := wire.execute(t, stream)
					if stream {
						if err != nil || wire.emitted != tc.frames || (wire.detail == nil) != tc.ok || (wire.failure == "") != tc.ok {
							t.Errorf("流式收尾错误：%+v %v", wire, err)
						}
						if wire.detail != nil && (wire.detail.HTTPStatus < 400 || wire.emitted > 0 && wire.detail.Retryable) {
							t.Error("已交付内容仍可重放或错误被判成功")
						}
					} else {
						var pe *core.PluginError
						if tc.ok {
							if err != nil || len(data) == 0 {
								t.Fatal("聚合未交付")
							}
						} else if len(data) != 0 || !errors.As(err, &pe) || pe.HTTPStatus < 400 {
							t.Errorf("非流式错误被判成功：%v", err)
						}
					}
				})
			})
		}
	}
}

func TestWBChatCancelEnvelope(t *testing.T) {
	for _, mode := range []string{"do", "read", "timeout", "broken", "text", "emit"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				wire := wbChatWire{}
				switch mode {
				case "do":
					wire.doErr = context.Canceled
				case "read":
					wire.readErr = fmt.Errorf("wrapped: %w", context.Canceled)
				case "timeout":
					wire.readErr = context.DeadlineExceeded
				case "broken":
					wire.readErr = io.ErrUnexpectedEOF
				case "text":
					wire.textCancel = true
				case "emit":
					wire.cancelEmit = true
					wire.body = `data: {"choices":[{"delta":{"content":"part"}}]}` + "\n\n"
				}
				data, err := wire.execute(t, mode == "emit")
				if mode == "emit" {
					if err != nil || wire.emitted != 1 || wire.reads != 1 || wire.detail != nil || wire.failure != "" {
						t.Fatalf("取消后仍读流或报错：%+v", wire)
					}
					return
				}
				var env struct {
					OK    bool
					Error *pluginabi.Error
				}
				if err == nil || len(data) != 0 || json.Unmarshal(core.ErrorEnvelopeFromError(err), &env) != nil || env.OK || env.Error == nil {
					t.Fatalf("缺失错误信封：%v", err)
				}
				e := env.Error
				if mode == "do" || mode == "read" {
					if e.HTTPStatus != 408 || e.Code != "upstream_client_canceled" || e.Retryable || e.RetryAfterSeconds != 0 {
						t.Errorf("取消映射错误：%+v", e)
					}
				} else if e.HTTPStatus != 502 || !e.Retryable || e.Code == "upstream_client_canceled" {
					t.Errorf("普通中断不能算取消：%+v", e)
				}
			})
		})
	}
}

// TestExecutorNonStreamingAggregatesUpstream 验证非流式执行的完整链路。
func TestExecutorNonStreamingAggregatesUpstream(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)
	host.addAccount("1", "cn-account", sampleCredentialJSON("cn", "cn1"))
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if strings.Contains(url, "/v2/chat/completions") {
			// 上游强制流式：非流式由插件侧聚合。
			return fakeUpstreamResponse{Status: http.StatusOK, Body: strings.Join([]string{
				`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"glm-5.2","choices":[{"index":0,"delta":{"role":"assistant","content":"你好"}}]}`,
				"",
				`data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"content":"，世界"}}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`,
				"",
				"data: [DONE]",
				"",
			}, "\n")}
		}
		// 国际版每日活跃奖励：热力图未点亮 → 上报信标 → 回读仍为 0 也算成功。
		if strings.Contains(url, "/activity/growth/heatmap") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{"cells":[{"date":"2026-10-18","score":0}]}}`,
			}
		}
		if strings.Contains(url, "/v2/report") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{}}`,
			}
		}
		return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
	})

	result := callMethod(t, pluginabi.MethodExecutorExecute, app.ExecutorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthID:  "1",
			Model:   "cn:glm-5.2",
			Format:  app.FormatChatCompletions,
			Payload: []byte(`{"model":"cn:glm-5.2","messages":[{"role":"user","content":"hi"}]}`),
		},
	})
	var response pluginapi.ExecutorResponse
	if errUnmarshal := json.Unmarshal(result, &response); errUnmarshal != nil {
		t.Fatalf("decode executor response: %v", errUnmarshal)
	}

	var aggregated struct {
		Object  string `json:"object"`
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			TotalTokens int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if errUnmarshal := json.Unmarshal(response.Payload, &aggregated); errUnmarshal != nil {
		t.Fatalf("decode aggregated payload: %v (raw=%s)", errUnmarshal, response.Payload)
	}
	if aggregated.Object != "chat.completion" {
		t.Fatalf("object = %q, want chat.completion", aggregated.Object)
	}
	if len(aggregated.Choices) != 1 || aggregated.Choices[0].Message.Content != "你好，世界" {
		t.Fatalf("content not aggregated as expected: %+v", aggregated.Choices)
	}
	if aggregated.Choices[0].FinishReason != "stop" {
		t.Fatalf("finish_reason = %q, want stop (default when upstream omits it)", aggregated.Choices[0].FinishReason)
	}
	// total_tokens 缺失时应由 prompt + completion 补齐。
	if aggregated.Usage.TotalTokens != 7 {
		t.Fatalf("total_tokens = %d, want 7 (derived)", aggregated.Usage.TotalTokens)
	}
}

// TestExecutorStreamEmitsNormalizedFrames 验证流式转发把帧规范化后投递。
func TestExecutorStreamEmitsNormalizedFrames(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)
	host.addAccount("1", "cn-account", sampleCredentialJSON("cn", "cn1"))
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if strings.Contains(url, "/v2/chat/completions") {
			return fakeUpstreamResponse{Status: http.StatusOK, Body: strings.Join([]string{
				`data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"A"}}],"session_id":"leak-me"}`,
				"",
				`data: {"choices":[{"index":0,"delta":{"content":"B"}}]}`,
				"",
				"data: [DONE]",
				"",
			}, "\n")}
		}
		// 国际版每日活跃奖励：热力图未点亮 → 上报信标 → 回读仍为 0 也算成功。
		if strings.Contains(url, "/activity/growth/heatmap") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{"cells":[{"date":"2026-10-18","score":0}]}}`,
			}
		}
		if strings.Contains(url, "/v2/report") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{}}`,
			}
		}
		return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
	})

	result := callMethod(t, pluginabi.MethodExecutorExecuteStream, app.ExecutorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthID:  "1",
			Model:   "cn:glm-5.2",
			Format:  app.FormatChatCompletions,
			Payload: []byte(`{"model":"cn:glm-5.2","messages":[{"role":"user","content":"hi"}]}`),
		},
		StreamID: "s1",
	})
	var response app.ExecutorStreamResponse
	if errUnmarshal := json.Unmarshal(result, &response); errUnmarshal != nil {
		t.Fatalf("decode stream response: %v", errUnmarshal)
	}
	if response.Headers.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream content-type = %q", response.Headers.Get("Content-Type"))
	}

	if !waitFor(t, 3e9, func() bool { return len(host.emittedChunks()) >= 2 }) {
		t.Fatalf("expected at least 2 emitted chunks, got %v", host.emittedChunks())
	}
	chunks := host.emittedChunks()
	for _, chunk := range chunks {
		if strings.Contains(chunk, "session_id") {
			t.Fatalf("upstream private field leaked to downstream: %s", chunk)
		}
		if !json.Valid([]byte(chunk)) {
			// 宿主负责 SSE 信封，executor 只投递裸 JSON。
			t.Fatalf("chat-completions chunk must be bare JSON, got %q", chunk)
		}
	}
	// 第二帧缺 id，应被续传为第一帧的 id。
	if !strings.Contains(chunks[1], `"id":"c1"`) {
		t.Fatalf("missing id must be backfilled from the first frame: %s", chunks[1])
	}
	// 流必须以一次 close 收尾。
	if !waitFor(t, 3e9, func() bool { return len(host.closedStreams()) == 1 }) {
		t.Fatalf("expected exactly one stream close, got %d", len(host.closedStreams()))
	}
	if len(host.streamErrors()) != 0 {
		t.Fatalf("successful stream must not report an error: %v", host.streamErrors())
	}
}

// TestExecutorStreamReportsUpstreamError 验证上游错误被上报为流失败。
func TestExecutorStreamReportsUpstreamError(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)
	host.addAccount("1", "cn-account", sampleCredentialJSON("cn", "cn1"))
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if strings.Contains(url, "/v2/chat/completions") {
			return fakeUpstreamResponse{
				Status: http.StatusTooManyRequests,
				Body:   `{"code":6004,"msg":"The model provider is rate-limiting requests."}`,
			}
		}
		// 国际版每日活跃奖励：热力图未点亮 → 上报信标 → 回读仍为 0 也算成功。
		if strings.Contains(url, "/activity/growth/heatmap") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{"cells":[{"date":"2026-10-18","score":0}]}}`,
			}
		}
		if strings.Contains(url, "/v2/report") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{}}`,
			}
		}
		return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
	})

	callMethod(t, pluginabi.MethodExecutorExecuteStream, app.ExecutorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			AuthID:  "1",
			Model:   "cn:glm-5.2",
			Payload: []byte(`{"model":"cn:glm-5.2","messages":[]}`),
		},
		StreamID: "s1",
	})

	if !waitFor(t, 3e9, func() bool { return len(host.streamErrors()) > 0 }) {
		t.Fatal("upstream 429 must surface as a stream failure")
	}
	if !strings.Contains(host.streamErrors()[0], "rate-limiting") {
		t.Fatalf("stream error should carry the upstream message verbatim: %v", host.streamErrors())
	}
}

// TestExecutorRejectsUnsupportedFormat 验证格式声明不一致时明确报错。
func TestExecutorRejectsUnsupportedFormat(t *testing.T) {
	installFakeHost(t)
	setupTestPlugin(t)

	raw, errHandle := testApp.HandleMethod(pluginabi.MethodExecutorExecute, mustMarshal(app.ExecutorRPCRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{AuthID: "1", Model: "cn:x", Format: "gemini"},
	}))
	if errHandle == nil {
		t.Fatalf("unsupported format must produce an error envelope, got %s", raw)
	}

	_ = workbuddy.RegionCN
	_ = http.StatusOK
}

func TestWBCheckinRefreshCompatibility(t *testing.T) {
	for _, mode := range []string{"same", "join", "failure"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				raw := personalCredentialJSON("cn", "checkin")
				h, _ := wbRenewalFixture(t, raw)
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				var refresh, precheck, claim, saves atomic.Int32
				release := make(chan struct{})
				hostbridge.Configure(func(cb, method string, payload any) (json.RawMessage, error) {
					if method == pluginabi.MethodHostAuthSave {
						saves.Add(1)
					}
					if method == pluginabi.MethodHostHTTPDo {
						var req struct {
							URL     string
							Headers http.Header
						}
						if err := json.Unmarshal(mustMarshal(payload), &req); err != nil {
							return nil, err
						}
						status, body := 200, `{"code":0,"data":{"credit":1}}`
						switch {
						case strings.HasSuffix(req.URL, "/checkin-activity-status"):
							if precheck.Add(1) > 2 {
								panic("多余预查")
							}
							body = `{"code":0,"data":{"active":true}}`
						case strings.HasSuffix(req.URL, "/daily-checkin"):
							n := claim.Add(1)
							if n > 2 {
								panic("多余签到")
							}
							want := "Bearer at-checkin"
							if n == 1 {
								status, body = 401, `{"code":0}`
							} else if mode == "join" {
								want = "Bearer new"
							}
							if req.Headers.Get("Authorization") != want {
								t.Error("签到用了错误的凭证")
							}
						case strings.HasSuffix(req.URL, "/auth/token/refresh"):
							if refresh.Add(1) > 2 {
								panic("多余续期")
							}
							body = `{"accessToken":"at-checkin"}`
							if mode == "failure" {
								status, body = 401, `{"code":12153}`
							}
							if mode == "join" {
								select {
								case <-release:
								case <-ctx.Done():
									return nil, ctx.Err()
								}
								body = `{"accessToken":"new","refreshToken":"new-refresh"}`
							}
						default:
							panic("意外业务请求")
						}
						return json.Marshal(map[string]any{"StatusCode": status, "Body": []byte(body)})
					}
					return h.call(cb, method, payload)
				})
				hostDone := make(chan error, 1)
				if mode == "join" {
					go func() {
						_, err := testApp.HandleMethod(pluginabi.MethodAuthRefresh, mustMarshal(pluginapi.AuthRefreshRequest{AuthID: "fixture-index", StorageJSON: []byte(raw)}))
						hostDone <- err
					}()
					synctest.Wait()
				}
				done := make(chan bool, 1)
				go func() {
					data, err := testApp.HandleMethod(pluginabi.MethodQuotaReset, mustMarshal(pluginapi.QuotaResetRequest{AuthID: "fixture-index"}))
					var env struct{ Result pluginapi.QuotaResetResponse }
					done <- err == nil && json.Unmarshal(data, &env) == nil && env.Result.Success
				}()
				if mode == "join" {
					synctest.Wait()
					// 只在 synctest 内推进单账号枚举的 accountGap，等待领取方进入续期。
					<-time.After(800 * time.Millisecond)
					synctest.Wait()
					if len(done) != 0 || claim.Load() != 1 || refresh.Load() != 1 {
						t.Error("未等宿主先发结果或重复续期")
					}
				}
				close(release)
				var success bool
				select {
				case success = <-done:
				case <-ctx.Done():
					t.Fatal("签到未退出")
				}
				if mode == "join" {
					select {
					case err := <-hostDone:
						if err != nil {
							t.Error("宿主首发失败", err)
						}
					case <-ctx.Done():
						t.Fatal("宿主续期未退出")
					}
				}
				want := int32(2)
				if mode == "failure" {
					want = 1
				}
				if success != (mode != "failure") || precheck.Load() != want || claim.Load() != want || refresh.Load() != 1 || saves.Load() != 0 {
					t.Fatalf("预查=%d 领取=%d 续期=%d 保存=%d", precheck.Load(), claim.Load(), refresh.Load(), saves.Load())
				}
			})
		})
	}
}

// TestQuotaResetDomesticAndGlobal 验证国内版走 daily-checkin 签到、
// 国际版走每日活跃奖励（活跃信标），两条路径都能成功重置。
func TestQuotaResetDomesticAndGlobal(t *testing.T) {
	host := installFakeHost(t)
	setupTestPlugin(t)

	host.addAccount("1", "cn-account", personalCredentialJSON("cn", "cn1"))
	host.addAccount("2", "global-account", sampleCredentialJSON("global", "g1"))
	// 企业账号（带 enterpriseId）：没有签到活动，应给出可解释的「不支持」。
	host.addAccount("3", "cn-enterprise-account", sampleCredentialJSON("cn", "cn-ent"))
	host.setUpstream(func(method, url, body string) fakeUpstreamResponse {
		if strings.Contains(url, "daily-checkin") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{"credit":10,"energy":5,"streak":3}}`,
			}
		}
		// 国际版每日活跃奖励：热力图未点亮 → 上报信标 → 回读仍为 0 也算成功。
		if strings.Contains(url, "/activity/growth/heatmap") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{"cells":[{"date":"2026-10-18","score":0}]}}`,
			}
		}
		if strings.Contains(url, "/v2/report") {
			return fakeUpstreamResponse{
				Status: http.StatusOK,
				Body:   `{"code":0,"data":{}}`,
			}
		}
		return fakeUpstreamResponse{Status: http.StatusNotFound, Body: `{"code":404}`}
	})

	// 国际版账号重置执行每日活跃奖励（活跃信标已上报）
	resGlobal := callMethod(t, pluginabi.MethodQuotaReset, pluginapi.QuotaResetRequest{AuthID: "2"})
	var respGlobal pluginapi.QuotaResetResponse
	if errUnmarshal := json.Unmarshal(resGlobal, &respGlobal); errUnmarshal != nil {
		t.Fatalf("decode global quota reset: %v", errUnmarshal)
	}
	if !respGlobal.Success {
		t.Fatalf("global account quota reset should run the daily bonus, message: %s", respGlobal.Message)
	}
	if !strings.Contains(respGlobal.Message, "活跃信标") {
		t.Fatalf("global quota reset message should mention the beacon, got: %s", respGlobal.Message)
	}

	// 国内版账号重置应成功执行签到
	resCN := callMethod(t, pluginabi.MethodQuotaReset, pluginapi.QuotaResetRequest{AuthID: "1"})
	var respCN pluginapi.QuotaResetResponse
	if errUnmarshal := json.Unmarshal(resCN, &respCN); errUnmarshal != nil {
		t.Fatalf("decode cn quota reset: %v", errUnmarshal)
	}
	if !respCN.Success {
		t.Fatalf("cn account quota reset should succeed, message: %s", respCN.Message)
	}

	// 企业账号打的 daily-checkin 恒返回 400 code 10001：不报失败，而是「不支持 + 原因」。
	resEnterprise := callMethod(t, pluginabi.MethodQuotaReset, pluginapi.QuotaResetRequest{AuthID: "3"})
	var respEnterprise pluginapi.QuotaResetResponse
	if errUnmarshal := json.Unmarshal(resEnterprise, &respEnterprise); errUnmarshal != nil {
		t.Fatalf("decode enterprise quota reset: %v", errUnmarshal)
	}
	if respEnterprise.Success {
		t.Fatal("企业账号没有签到活动，不能报成功")
	}
	if !strings.Contains(respEnterprise.Message, "企业账号") {
		t.Fatalf("enterprise quota reset message should explain the reason, got: %s", respEnterprise.Message)
	}
}

// TestFormatSSEChunk 验证流式分片格式化确保满足 SSE 标准规范（以 data: 开头，以 \n\n 结尾）。
func TestFormatSSEChunk(t *testing.T) {
	// 1. 裸 JSON 分片自动补全 data: 与 \n\n
	out := app.FormatSSEChunk([]byte(`{"id":"1"}`))
	if string(out) != "data: {\"id\":\"1\"}\n\n" {
		t.Errorf("unexpected format: %q", string(out))
	}

	// 2. 已有 data: 前缀的分片确保末尾有 \n\n
	out = app.FormatSSEChunk([]byte("data: {\"id\":\"2\"}\n\n"))
	if string(out) != "data: {\"id\":\"2\"}\n\n" {
		t.Errorf("unexpected format: %q", string(out))
	}

	// 3. 裸 [DONE] 标记补全为 data: [DONE]\n\n
	out = app.FormatSSEChunk([]byte("[DONE]"))
	if string(out) != "data: [DONE]\n\n" {
		t.Errorf("unexpected format: %q", string(out))
	}

	// 4. 空分片返回 nil
	if out = app.FormatSSEChunk(nil); out != nil {
		t.Errorf("expected nil for empty payload, got %q", string(out))
	}
	if out = app.FormatSSEChunk([]byte("   \n\r  ")); out != nil {
		t.Errorf("expected nil for whitespace payload, got %q", string(out))
	}
}

func TestWBEvidencePolicySeparation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		body, reason string
		err          error
		cool         bool
	}{
		{"blocked", 400, `{"code":11102}`, "model_unavailable", nil, false}, {"missing", 404, `{"code":11102}`, "model_unavailable", nil, false},
		{"model", 200, `data: {"error":{"code":11102}}`, "model_unavailable", nil, false},
		{"credit", 200, `data: {"code":14018}`, "exhausted", nil, false}, {"cooled", 200, `data: {"error":{"code":14018}}`, "exhausted", nil, true},
		{"rate", 429, `{"code":6004}`, "rate_limited", nil, false}, {"read", 200, "", "interrupted", io.ErrUnexpectedEOF, false},
		{"timeout", 200, "", "network", context.DeadlineExceeded, false}, {"canceled", 200, "", "", context.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				wire := wbChatWire{body: tc.body, status: tc.status, readErr: tc.err}
				_, _ = wire.execute(t, true)
				d := wbDiagnostic(t)
				events, _ := d["events"].([]any)
				if tc.reason == "" {
					if len(events) > 0 || wire.detail != nil {
						t.Fatal("取消记为上游故障")
					}
					return
				}
				if len(events) != 1 {
					t.Fatalf("期望一条独立事件 %v", d)
				}
				e := events[0].(map[string]any)
				if e["reason"] != tc.reason || e["count"] != float64(1) || (e["plugin_until"] != nil) != tc.cool || e["recover_at"] != nil {
					t.Errorf("诊断与策略混淆 %v", d)
				}
				if tc.cool {
					_, _ = testApp.HandleMethod(pluginabi.MethodExecutorExecute, mustMarshal(app.ExecutorRPCRequest{ExecutorRequest: pluginapi.ExecutorRequest{AuthID: "fixture-index", Model: "cn:glm-5.2", Format: app.FormatChatCompletions, Payload: []byte(`{"messages":[]}`)}}))
					events, _ = wbDiagnostic(t)["events"].([]any)
					if len(events) != 2 || wire.opened != 1 || !strings.Contains(string(mustMarshal(events)), `"cooldown"`) {
						t.Fatal("冷却被当成新上游请求")
					}
				}
			})
		})
	}
}
