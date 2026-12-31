package app

// 续期凭证写回的回归：宿主热更新与落盘必须是同一份内容，且 uid 与文件名同拼写
// （Windows 上宿主会按文件名与 uid 各登记一次，大小写不同就是两条账号）。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/auth"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
)

func TestWBSaveMatrix(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hot, disk core.SaveState
	}{
		{"both", core.SaveOK, core.SaveOK}, {"hotError", core.SaveFailed, core.SaveOK},
		{"noPath", core.SaveOK, core.SaveFailed}, {"bothError", core.SaveFailed, core.SaveFailed},
		{"replaced", core.SaveOK, core.SaveFailed}, {"removed", core.SaveOK, core.SaveFailed},
		{"broken", core.SaveSkipped, core.SaveSkipped}, {"canceled", core.SaveSkipped, core.SaveSkipped},
		{"cancelAfterHot", core.SaveOK, core.SaveSkipped}, {"hostRebind", core.SaveOK, core.SaveFailed},
		{"tempError", core.SaveOK, core.SaveFailed}, {"diskEdited", core.SaveOK, core.SaveOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := New(Options{Factories: BuiltinFactories()})
			if err != nil {
				t.Fatal(err)
			}
			v, _ := a.registry.ByID("workbuddycn")
			const name = "workbuddycn-case.json"
			const raw = `{"vendor":"workbuddycn","uid":"id","accessToken":"a","refreshToken":"ra","note":9007199254740993,"disabled":true}`
			const rebound = `{"vendor":"workbuddycn","uid":"id","accessToken":"z","refreshToken":"rz"}`
			before, _ := v.Parse([]byte(raw), name)
			next, _ := v.Parse([]byte(`{"uid":"id","accessToken":"b","refreshToken":"rb"}`), name)
			v.(core.RenewalProvider).Renewals().Bind(before)
			root := t.TempDir()
			dir := filepath.Join(root, "auth")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, name)
			if tc.name == "noPath" || tc.name == "bothError" {
				path = ""
			} else if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.name == "diskEdited" {
				edited := strings.Replace(raw, `"disabled":true`, `"disabled":false,"other":9007199254740995`, 1)
				if err := os.WriteFile(path, []byte(edited), 0600); err != nil {
					t.Fatal(err)
				}
			}
			entry := core.HostAuth{Name: name, AuthIndex: "idx", Path: path, Provider: core.ProviderKey}
			item := auth.Account{Vendor: v, Entry: entry, Credential: before, FilePath: path, RawJSON: []byte(raw)}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.name == "canceled" {
				cancel()
			}
			if tc.name == "broken" {
				item.RawJSON = []byte(`{`)
			}
			var saved pluginapi.HostAuthSaveRequest
			calls := 0
			hostbridge.Configure(func(_ string, method string, payload any) (json.RawMessage, error) {
				switch method {
				case pluginabi.MethodHostAuthList:
					return json.Marshal([]core.HostAuth{entry})
				case pluginabi.MethodHostAuthGet:
					body := raw
					if tc.name == "hostRebind" && calls > 0 {
						body = rebound
					}
					return json.Marshal(pluginapi.HostAuthGetResponse{JSON: json.RawMessage(body), Path: path})
				case pluginabi.MethodHostAuthSave:
					calls++
					if calls > 1 {
						t.Fatal("重复热更新")
					}
					saved = payload.(pluginapi.HostAuthSaveRequest)
					if tc.name == "replaced" {
						if err := os.WriteFile(path, []byte(rebound), 0600); err != nil {
							t.Fatal(err)
						}
					}
					if tc.name == "removed" {
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
					}
					if tc.name == "tempError" {
						// 热更新返回前移走目录，原路径已不能创建同目录临时文件。
						moved := filepath.Join(root, "moved")
						if err := os.Rename(dir, moved); err != nil {
							t.Fatal(err)
						}
						dir = moved
					}
					if tc.name == "cancelAfterHot" {
						cancel()
					}
					if tc.hot == core.SaveFailed {
						return nil, fmt.Errorf("模拟宿主写入失败")
					}
					return json.RawMessage(`{}`), nil
				}
				panic("意外 RPC")
			})
			defer hostbridge.Configure(nil)
			d := taskDeps{app: a}
			saver, ok := any(d).(interface {
				SaveRenewal(context.Context, string, auth.Account, *core.Credential) core.SaveOutcome
			})
			if !ok {
				t.Fatal("缺少分项保存回执")
			}
			out := saver.SaveRenewal(ctx, "cb", item, next)
			if out.Hot != tc.hot || out.Disk != tc.disk || (calls == 0) != (tc.hot == core.SaveSkipped) {
				t.Fatalf("保存=%+v，宿主调用=%d", out, calls)
			}
			if calls != 0 && saved.Name != name {
				t.Fatal("宿主保存文件名不一致")
			}
			if tc.name == "tempError" {
				if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
					t.Fatal("不能擅自恢复目录")
				}
				path = filepath.Join(dir, name)
			}
			if path != "" {
				onDisk, readErr := os.ReadFile(path)
				switch {
				case tc.name == "removed":
					if !os.IsNotExist(readErr) {
						t.Fatal("删除后又恢复了文件")
					}
				case tc.name == "replaced":
					if string(onDisk) != rebound {
						t.Fatal("覆盖了新授权")
					}
				case tc.disk == core.SaveOK:
					if readErr != nil || string(saved.JSON) != string(onDisk) {
						t.Fatal("宿主与磁盘不是同一 payload")
					}
					var doc map[string]json.RawMessage
					if json.Unmarshal(onDisk, &doc) != nil || string(doc["note"]) != "9007199254740993" || string(doc["refreshToken"]) != `"rb"` {
						t.Fatal("落盘字段失真")
					}
					if tc.name == "diskEdited" {
						if string(doc["disabled"]) != "false" || string(doc["other"]) != "9007199254740995" {
							t.Fatal("覆盖了最新文件上的启停或其他字段")
						}
					} else if string(doc["disabled"]) != "true" {
						t.Fatal("停用标记丢失")
					}
				default:
					if string(onDisk) != raw {
						t.Fatal("异常情况下写入了原文件")
					}
				}
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range entries {
				if f.Name() != name {
					t.Fatal("遗留临时文件")
				}
			}
		})
	}
}

func TestWBHostDeliveryFence(t *testing.T) {
	a, err := New(Options{Factories: BuiltinFactories()})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := a.registry.ByID("workbuddycn")
	r := v.(core.RenewalProvider).Renewals()
	const name = "workbuddycn-fence.json"
	const raw = `{"vendor":"workbuddycn","accessToken":"a","refreshToken":"ra","uid":"u","custom":9007199254740993}`
	old, _ := v.Parse([]byte(raw), name)
	r.Bind(old)
	calls := 0
	hostbridge.Configure(func(_ string, method string, payload any) (json.RawMessage, error) {
		switch method {
		case pluginabi.MethodHostAuthList:
			return json.Marshal([]core.HostAuth{{ID: "short", Name: name, Provider: core.ProviderKey, AuthIndex: "index"}})
		case pluginabi.MethodHostAuthGet:
			return json.Marshal(pluginapi.HostAuthGetResponse{JSON: json.RawMessage(raw)})
		case pluginabi.MethodHostHTTPDo:
			calls++
			if calls > 2 {
				panic("多余换取")
			}
			value := []string{"b", "c"}[calls-1]
			return json.Marshal(map[string]any{"StatusCode": 200, "Body": []byte(fmt.Sprintf(`{"accessToken":"%s","refreshToken":"r%s","expiresIn":60}`, value, value))})
		default:
			panic("交付不应触发写回")
		}
	})
	defer hostbridge.Configure(nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	save := func(core.RenewalResult) (core.SaveOutcome, error) {
		return core.SaveOutcome{Hot: core.SaveOK, Disk: core.SaveOK}, nil
	}
	b, err := r.Do(ctx, v, old, core.RenewalManual, save)
	if err != nil {
		t.Fatal(err)
	}
	rpc := authRefreshRPCRequest{AuthRefreshRequest: pluginapi.AuthRefreshRequest{AuthID: "short", StorageJSON: []byte(raw)}}
	deliverer, ok := any(a).(interface {
		deliverRenewal(context.Context, authRefreshRPCRequest, core.Vendor, core.RenewalResult) ([]byte, error)
	})
	if !ok {
		t.Fatal("缺少宿主最终交付复核")
	}
	start := make(chan struct{})
	done := make(chan []byte, 1)
	go func() {
		select {
		case <-start:
		case <-ctx.Done():
			return
		}
		data, e := deliverer.deliverRenewal(ctx, rpc, v, b)
		if e != nil {
			t.Error(e)
		}
		done <- data
	}()
	c, err := r.Do(ctx, v, b.Credential, core.RenewalManual, save)
	if err != nil {
		t.Fatal(err)
	}
	close(start)
	var env struct {
		OK     bool
		Result pluginapi.AuthRefreshResponse
	}
	select {
	case data := <-done:
		if err := json.Unmarshal(data, &env); err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	response := env.Result.Auth
	parsed, err := v.Parse(response.StorageJSON, name)
	if !env.OK || err != nil || parsed.TokenValue() != "c" || response.ID != "short" || response.Metadata["refresh_token"] != "rc" || response.Metadata["expires_at"] != float64(c.Credential.ExpiresAtValue()) || !strings.Contains(string(response.StorageJSON), "9007199254740993") {
		t.Fatal("交付了旧修订或元数据失真")
	}
	rebound, _ := v.Parse([]byte(`{"accessToken":"z","refreshToken":"rz"}`), name)
	r.Bind(rebound)
	if data, err := deliverer.deliverRenewal(ctx, rpc, v, b); err == nil || len(data) != 0 || calls != 2 {
		t.Fatal("跨授权交付了旧回包")
	}
}

// writeStubVendor 是只满足 core.Vendor 的最小实现；mergeStorageJSON 非 nil 时
// 额外实现 core.StorageMerger。
type writeStubVendor struct {
	mergeStorageJSON func(original []byte) ([]byte, error)
}

func (v *writeStubVendor) ID() string          { return "zcode" }
func (v *writeStubVendor) Name() string        { return "ZCode" }
func (v *writeStubVendor) Region() string      { return "global" }
func (v *writeStubVendor) ModelPrefix() string { return "" }

func (v *writeStubVendor) Match(string, string, map[string]any) bool { return true }

func (v *writeStubVendor) Parse([]byte, string) (*core.Credential, error) {
	return nil, fmt.Errorf("not used in this test")
}

func (v *writeStubVendor) StaticModels(context.Context) ([]pluginapi.ModelInfo, error) {
	return nil, nil
}

func (v *writeStubVendor) Execute(context.Context, *core.Credential, *core.ExecuteRequest) (*pluginapi.ExecutorResponse, error) {
	return nil, fmt.Errorf("not used in this test")
}

func (v *writeStubVendor) ExecuteStream(context.Context, *core.Credential, *core.ExecuteRequest, core.StreamSink) error {
	return fmt.Errorf("not used in this test")
}

// writeTestVendor 只在 mergeStorageJSON 非 nil 时才满足 core.StorageMerger。
type writeTestVendor struct{ *writeStubVendor }

func (v *writeTestVendor) MergeStorageJSON(original []byte, _ *core.Credential) ([]byte, error) {
	return v.mergeStorageJSON(original)
}

const (
	writeTestFile = "zcode-eyJh---1KC8.json"
	writeTestRaw  = "{\"vendor\":\"zcode\",\"uid\":\"zcode-eyjh---1kc8\",\"jwt_token\":\"t\"}"
)

// TestSaveRefreshedCredentialAlignsHostAndDisk 覆盖写回的三条路径：
// 合并成功、合并失败（非 StorageMerger）、宿主保存失败。
func TestSaveRefreshedCredentialAlignsHostAndDisk(t *testing.T) {
	merging := func() *writeTestVendor {
		return &writeTestVendor{writeStubVendor: &writeStubVendor{
			mergeStorageJSON: func(original []byte) ([]byte, error) { return original, nil },
		}}
	}
	cases := []struct {
		name         string
		vendor       core.Vendor
		hostFails    bool
		wantHostSave bool
	}{
		{name: "合并成功", vendor: merging(), wantHostSave: true},
		// 没有 StorageMerger 时凭证没有变化，不该惊动宿主；但落盘内容仍要归一。
		{name: "供应商不支持合并", vendor: &writeStubVendor{}},
		{name: "宿主保存失败", vendor: merging(), hostFails: true, wantHostSave: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, writeTestFile)
			if errWrite := os.WriteFile(path, []byte(writeTestRaw), 0o600); errWrite != nil {
				t.Fatalf("seed credential: %v", errWrite)
			}

			var handed pluginapi.HostAuthSaveRequest
			saveCalls := 0
			hostbridge.Configure(func(callbackID, method string, payload any) (json.RawMessage, error) {
				if method != pluginabi.MethodHostAuthSave {
					return nil, fmt.Errorf("unexpected host method %s", method)
				}
				saveCalls++
				raw, errMarshal := json.Marshal(payload)
				if errMarshal != nil {
					return nil, errMarshal
				}
				if errUnmarshal := json.Unmarshal(raw, &handed); errUnmarshal != nil {
					return nil, errUnmarshal
				}
				if testCase.hostFails {
					return nil, fmt.Errorf("host rejected the save")
				}
				return json.RawMessage("{}"), nil
			})
			t.Cleanup(func() { hostbridge.Configure(nil) })

			app := &App{}
			app.saveRefreshedCredential(context.Background(), "cb-1", testCase.vendor,
				core.HostAuth{Name: writeTestFile, Path: path}, []byte(writeTestRaw), nil, path)

			disk, errRead := os.ReadFile(path)
			if errRead != nil {
				t.Fatalf("read credential: %v", errRead)
			}
			var fields map[string]json.RawMessage
			if errUnmarshal := json.Unmarshal(disk, &fields); errUnmarshal != nil {
				t.Fatalf("disk payload is not json: %v", errUnmarshal)
			}
			var uid string
			if errUnmarshal := json.Unmarshal(fields["uid"], &uid); errUnmarshal != nil {
				t.Fatalf("uid: %v", errUnmarshal)
			}
			if uid != "zcode-eyJh---1KC8" {
				t.Fatalf("disk uid = %q，want 与文件名一致", uid)
			}
			if _, errStat := os.Stat(path + ".tmp"); !os.IsNotExist(errStat) {
				t.Fatalf("临时文件未清理：%v", errStat)
			}
			wantSaveCalls := 0
			if testCase.wantHostSave {
				wantSaveCalls = 1
			}
			if saveCalls != wantSaveCalls {
				t.Fatalf("host.auth.save 调用次数 = %d，want %d", saveCalls, wantSaveCalls)
			}
			if !testCase.wantHostSave {
				return
			}
			// 宿主与磁盘必须是同一份内容（ABI 编码会把 RawMessage 压成单行，
			// 所以比语义而不是比字节）。
			if !sameJSON(t, handed.JSON, disk) {
				t.Fatalf("host = %s\ndisk = %s", handed.JSON, disk)
			}
			if handed.Name != writeTestFile {
				t.Fatalf("host name = %q", handed.Name)
			}
		})
	}
}

// sameJSON 比较两份 JSON 的语义（宿主编码会改写空白与键序）。
func sameJSON(t *testing.T, left, right []byte) bool {
	t.Helper()
	var leftValue, rightValue any
	if errUnmarshal := json.Unmarshal(left, &leftValue); errUnmarshal != nil {
		t.Fatalf("left is not json: %v", errUnmarshal)
	}
	if errUnmarshal := json.Unmarshal(right, &rightValue); errUnmarshal != nil {
		t.Fatalf("right is not json: %v", errUnmarshal)
	}
	leftJSON, _ := json.Marshal(leftValue)
	rightJSON, _ := json.Marshal(rightValue)
	return string(leftJSON) == string(rightJSON)
}
