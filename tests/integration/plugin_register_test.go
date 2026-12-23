package tests

import (
	"encoding/json"
	"testing"

	"freetier2api-plugin/cpasdk/pluginabi"
	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/app"
)

// TestRegisterReturnsFullContract 验证注册响应满足宿主契约。
func TestRegisterReturnsFullContract(t *testing.T) {
	installFakeHost(t)
	cfg := setupTestPlugin(t)

	result := callMethod(t, pluginabi.MethodPluginRegister, app.LifecycleRequest{ConfigYAML: buildConfigYAML(cfg), SchemaVersion: pluginabi.SchemaVersion})
	var reg app.RegistrationInfo
	if errUnmarshal := json.Unmarshal(result, &reg); errUnmarshal != nil {
		t.Fatalf("decode registration: %v", errUnmarshal)
	}

	if reg.SchemaVersion != pluginabi.SchemaVersion {
		t.Fatalf("schema_version = %d, want %d", reg.SchemaVersion, pluginabi.SchemaVersion)
	}
	if reg.Metadata.Version != "test" {
		t.Fatalf("metadata.version = %q, want %q", reg.Metadata.Version, "test")
	}
	if reg.Metadata.Name != "Zhenghe FreeLLM 2API" {
		t.Fatalf("metadata.name = %q, want %q", reg.Metadata.Name, "Zhenghe FreeLLM 2API")
	}
	if reg.Metadata.Author != "970196899" {
		t.Fatalf("metadata.author = %q, want %q", reg.Metadata.Author, "970196899")
	}
	if reg.Metadata.GitHubRepository != "https://github.com/970196899/CLIProxyAPI-zhenghefreellm2api-plugin" {
		t.Fatalf("metadata.github_repository = %q", reg.Metadata.GitHubRepository)
	}
	capabilities := reg.Capabilities
	if !capabilities.ResponseBeforeTranslator || !capabilities.ModelProvider || !capabilities.AuthProvider || !capabilities.Executor ||
		!capabilities.QuotaProvider || !capabilities.ManagementAPI {
		t.Fatalf("all base capabilities must be declared: %+v", capabilities)
	}
	if len(capabilities.ExecutorAuthProviders) != 0 {
		t.Fatalf("executor_auth_providers must stay empty, got %v", capabilities.ExecutorAuthProviders)
	}
	// model.for_auth 只在 executor_model_scope 含 oauth/both 时才被宿主调用；
	// 声明错会让 realm 隔离静默失效。反过来，声明 both 会让宿主把 static 目录
	// 另外注册成一个 model-registry 客户端，与按凭证注册的客户端重复计数——
	// 删除凭证后模型停在 refcount 1（issue #58 的幽灵模型）。
	if capabilities.ExecutorModelScope != string(pluginapi.ExecutorModelScopeOAuth) {
		t.Fatalf("executor_model_scope = %q, want %q (models are auth-bound only)",
			capabilities.ExecutorModelScope, pluginapi.ExecutorModelScopeOAuth)
	}
	// 只声明 chat-completions：多协议由宿主翻译。
	if len(capabilities.ExecutorInputFormats) != 1 || capabilities.ExecutorInputFormats[0] != app.FormatChatCompletions {
		t.Fatalf("executor_input_formats = %v, want [%s]", capabilities.ExecutorInputFormats, app.FormatChatCompletions)
	}
	if len(capabilities.ExecutorOutputFormats) != 1 || capabilities.ExecutorOutputFormats[0] != app.FormatChatCompletions {
		t.Fatalf("executor_output_formats = %v, want [%s]", capabilities.ExecutorOutputFormats, app.FormatChatCompletions)
	}
	assertNoForbiddenCapabilitiesJSON(t, result)
}

func assertNoForbiddenCapabilitiesJSON(t *testing.T, registrationRaw []byte) {
	t.Helper()
	var top map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(registrationRaw, &top); errUnmarshal != nil {
		t.Fatalf("decode raw registration: %v", errUnmarshal)
	}
	var capsObj map[string]any
	if errUnmarshal := json.Unmarshal(top["capabilities"], &capsObj); errUnmarshal != nil {
		t.Fatalf("decode raw capabilities: %v", errUnmarshal)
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
}

// TestRegisterAndReconfigureNegotiatesSchema 验证同一实例在 register/reconfigure 生命周期下按宿主版本降级与封顶。
func TestRegisterAndReconfigureNegotiatesSchema(t *testing.T) {
	installFakeHost(t)
	cfg := setupTestPlugin(t)
	cfgYAML := buildConfigYAML(cfg)

	steps := []struct {
		name    string
		method  string
		payload any
		wantVer uint32
	}{
		{"register 11", pluginabi.MethodPluginRegister, app.LifecycleRequest{ConfigYAML: cfgYAML, SchemaVersion: 11}, 11},
		{"reconfigure 10", pluginabi.MethodPluginReconfigure, app.LifecycleRequest{ConfigYAML: cfgYAML, SchemaVersion: 10}, 10},
		{"reconfigure 6", pluginabi.MethodPluginReconfigure, app.LifecycleRequest{ConfigYAML: cfgYAML, SchemaVersion: 6}, 6},
		{"reconfigure missing schema_version", pluginabi.MethodPluginReconfigure, map[string]any{"config_yaml": cfgYAML}, 1},
		{"reconfigure 13", pluginabi.MethodPluginReconfigure, app.LifecycleRequest{ConfigYAML: cfgYAML, SchemaVersion: 13}, 13},
		{"reconfigure 99 capped at 13", pluginabi.MethodPluginReconfigure, app.LifecycleRequest{ConfigYAML: cfgYAML, SchemaVersion: 99}, 13},
	}

	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			result := callMethod(t, step.method, step.payload)
			var reg app.RegistrationInfo
			if errUnmarshal := json.Unmarshal(result, &reg); errUnmarshal != nil {
				t.Fatalf("decode registration: %v", errUnmarshal)
			}
			if reg.SchemaVersion != step.wantVer {
				t.Fatalf("schema_version = %d, want %d", reg.SchemaVersion, step.wantVer)
			}
			if reg.Metadata.Name != "Zhenghe FreeLLM 2API" ||
				reg.Metadata.Author != "970196899" ||
				reg.Metadata.GitHubRepository != "https://github.com/970196899/CLIProxyAPI-zhenghefreellm2api-plugin" {
				t.Fatalf("metadata identity changed unexpectedly: %+v", reg.Metadata)
			}
			if !testApp.BackgroundRunning() {
				t.Fatal("background work must stay running")
			}
			assertNoForbiddenCapabilitiesJSON(t, result)
		})
	}
}

// TestReconfigureKeepsBackgroundRunning 验证热更新返回完整注册响应且不重启后台。
func TestReconfigureKeepsBackgroundRunning(t *testing.T) {
	installFakeHost(t)
	cfg := setupTestPlugin(t)

	callMethod(t, pluginabi.MethodPluginRegister, app.LifecycleRequest{ConfigYAML: buildConfigYAML(cfg), SchemaVersion: pluginabi.SchemaVersion})
	if !testApp.BackgroundRunning() {
		t.Fatal("background work must start on register")
	}

	result := callMethod(t, pluginabi.MethodPluginReconfigure, app.LifecycleRequest{ConfigYAML: buildConfigYAML(cfg), SchemaVersion: pluginabi.SchemaVersion})
	var reg app.RegistrationInfo
	if errUnmarshal := json.Unmarshal(result, &reg); errUnmarshal != nil {
		t.Fatalf("decode reconfigure response: %v", errUnmarshal)
	}
	if reg.Metadata.Name == "" {
		t.Fatal("reconfigure must return the full registration shape")
	}
	if !testApp.BackgroundRunning() {
		t.Fatal("reconfigure must not stop the background work")
	}
}

// TestUnknownMethodReturnsEnvelopeNotError 验证未知方法以信封形式报错。
func TestUnknownMethodReturnsEnvelopeNotError(t *testing.T) {
	installFakeHost(t)
	setupTestPlugin(t)

	raw, errHandle := testApp.HandleMethod("no.such.method", nil)
	if errHandle != nil {
		t.Fatalf("unknown method must not return a Go error: %v", errHandle)
	}
	var env struct {
		OK    bool `json:"ok"`
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if errUnmarshal := json.Unmarshal(raw, &env); errUnmarshal != nil {
		t.Fatalf("decode envelope: %v", errUnmarshal)
	}
	if env.OK || env.Error == nil || env.Error.Code != "unknown_method" {
		t.Fatalf("want unknown_method envelope, got %s", raw)
	}
}

// TestAuthParseRecognizesOwnCredential 验证凭证归属判定。
func TestAuthParseRecognizesOwnCredential(t *testing.T) {
	installFakeHost(t)
	setupTestPlugin(t)

	cases := []struct {
		name       string
		fileName   string
		provider   string
		body       string
		wantHandle bool
	}{
		{"nested credential", "workbuddy-abc.json", "", sampleCredentialJSON("cn", "abc"), true},
		// 生产环境的真实形态：workbuddy-<uuid>.json，只有 auth+account 两个键、
		// 没有 type 字段也没有 device_token。这是用户实际放进 auths/ 的文件。
		{"real world uuid file", "workbuddy-79fdc1fc-de43-40da-b6f0-fe05d9e4367b.json", "",
			`{"account":{"enterpriseId":"","nickname":"x","uid":"79fdc1fc-de43-40da-b6f0-fe05d9e4367b"},
			  "auth":{"accessToken":"at","domain":"www.codebuddy.cn","expiresAt":1792274401,
			          "realm":"cn","refreshToken":"rt"}}`, true},
		// 扁平形态靠文件名约定归属（顶层 token 是通用字段，不能作判据）。
		{"flat credential with proper name", "workbuddy-wb.json", "", `{"accessToken":"at","uid":"u1"}`, true},
		{"provider hint", "other.json", app.ProviderKey, `{"accessToken":"at"}`, true},
		// 文件名与结构都不指向本插件：必须拒绝，否则会误吞别家的凭证。
		{"ambiguous flat file", "wb.json", "", `{"accessToken":"at","uid":"u1"}`, false},
		{"foreign provider", "claude.json", "anthropic", `{"access_token":"x","refresh_token":"y"}`, false},
		{"not json", "notes.json", "", "this is not json", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			result := callMethod(t, pluginabi.MethodAuthParse, pluginapi.AuthParseRequest{
				Provider: testCase.provider,
				FileName: testCase.fileName,
				RawJSON:  []byte(testCase.body),
			})
			var response pluginapi.AuthParseResponse
			if errUnmarshal := json.Unmarshal(result, &response); errUnmarshal != nil {
				t.Fatalf("decode parse response: %v", errUnmarshal)
			}
			if response.Handled != testCase.wantHandle {
				t.Fatalf("handled = %v, want %v", response.Handled, testCase.wantHandle)
			}
			if !testCase.wantHandle {
				return
			}
			if response.Auth.Provider != app.ProviderKey {
				t.Fatalf("provider = %q, want %q", response.Auth.Provider, app.ProviderKey)
			}
			if response.Auth.FileName != testCase.fileName {
				t.Fatalf("file_name = %q, want %q", response.Auth.FileName, testCase.fileName)
			}
		})
	}
}

// TestAuthParsePutsRefreshTokenInMetadata 验证宿主刷新依赖的契约。
//
// 宿主判断「这个凭证能不能刷新」看的是 Metadata 里的 refresh_token。
// 缺了它，OAuth 账号的 access token 过期后永远不会被续期。
func TestAuthParsePutsRefreshTokenInMetadata(t *testing.T) {
	installFakeHost(t)
	setupTestPlugin(t)

	result := callMethod(t, pluginabi.MethodAuthParse, pluginapi.AuthParseRequest{
		FileName: "workbuddy-x.json",
		RawJSON:  []byte(sampleCredentialJSON("cn", "x")),
	})
	var response pluginapi.AuthParseResponse
	if errUnmarshal := json.Unmarshal(result, &response); errUnmarshal != nil {
		t.Fatalf("decode parse response: %v", errUnmarshal)
	}
	if response.Auth.Metadata["refresh_token"] == nil {
		t.Fatal("metadata.refresh_token is required for host-driven refresh")
	}
	if response.Auth.Metadata["realm"] != "cn" {
		t.Fatalf("metadata.realm = %v, want cn", response.Auth.Metadata["realm"])
	}
	// 账号令牌绝不回传到 metadata/attributes（只有 StorageJSON 里可以有）。
	for _, key := range []string{"access_token", "token", "device_token"} {
		if _, okKey := response.Auth.Metadata[key]; okKey {
			t.Fatalf("metadata must not leak %q", key)
		}
	}
	if _, okKey := response.Auth.Attributes["access_token"]; okKey {
		t.Fatal("attributes must not leak access_token")
	}
}

// TestRegisterWithHostEnabledOnly 锁住「插件配置里只留宿主自己的启用开关」这个约定：
// 宿主只会往配置块里塞 enabled / priority，插件不声明任何配置字段也必须能起来。
func TestRegisterWithHostEnabledOnly(t *testing.T) {
	installFakeHost(t)
	t.Setenv("FREETIER2API_PLUGIN_HOME", t.TempDir())

	instance, errNew := app.New(app.Options{Version: "test", Factories: app.BuiltinFactories()})
	if errNew != nil {
		t.Fatalf("new app: %v", errNew)
	}
	testApp = instance
	t.Cleanup(func() {
		instance.StopBackgroundWork()
		instance.WaitPluginStreams(0)
		testApp = nil
	})

	result := callMethod(t, pluginabi.MethodPluginRegister, app.LifecycleRequest{
		ConfigYAML:    []byte("enabled: true\npriority: 1\n"),
		SchemaVersion: pluginabi.SchemaVersion,
	})
	var reg app.RegistrationInfo
	if errUnmarshal := json.Unmarshal(result, &reg); errUnmarshal != nil {
		t.Fatalf("decode registration: %v", errUnmarshal)
	}
	if reg.SchemaVersion != pluginabi.SchemaVersion {
		t.Fatalf("schema_version = %d, want %d", reg.SchemaVersion, pluginabi.SchemaVersion)
	}
	if reg.Metadata.Version == "" {
		t.Fatal("metadata.version must not be empty")
	}
	if len(reg.Metadata.ConfigFields) != 0 {
		t.Fatalf("config_fields must stay empty, got %d", len(reg.Metadata.ConfigFields))
	}
}
