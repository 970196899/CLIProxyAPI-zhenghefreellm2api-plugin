package app

// 本文件实现 auth provider 能力：
//   - 凭证识别/解析/刷新与登录分发；
//   - 续期后的凭证合并写回（宿主热更新 + 磁盘兜底）。
//
// 登录协议与续期链路由各供应商实现；根层只做路由、错误分类与状态码映射。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/auth"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
	"freetier2api-plugin/internal/logger"
)

const (
	// authRefreshInterval 是凭证校验成功后的下次刷新间隔。
	authRefreshInterval = 30 * time.Minute
	// authRefreshRetryAfter 是遇到抖动错误时的重试间隔。
	authRefreshRetryAfter = 5 * time.Minute
	// authRefreshHTTPTimeout 是刷新校验的请求上限。
	authRefreshHTTPTimeout = 60 * time.Second
	// credentialCacheTTL 是凭证回源查找的缓存时长。
	//
	// 凭证轮换主要由宿主驱动（它会把新 StorageJSON 交给各能力），
	// 这里的缓存主要服务管理页轮询：30 秒既够用又能及时看到换号。
	credentialCacheTTL = 30 * time.Second
)

// authParseRPCRequest 与宿主的 auth.parse 请求对齐。
type authParseRPCRequest struct {
	pluginapi.AuthParseRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

// authRefreshRPCRequest 与宿主的 auth.refresh 请求对齐。
type authRefreshRPCRequest struct {
	pluginapi.AuthRefreshRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

// handleAuthParse 识别并解析本插件的凭证文件。
//
// 归属判定交给 core.ResolveVendor（三级：vendor 字段 → 文件名前缀 → 内容嗅探），
// 解析本身交给命中的供应商实例。这样新增供应商不需要改这里。
//
// 既不能漏认自己的文件，也不能把别的 provider 的凭证误吞——误吞会让宿主
// 用本插件的结构覆盖对方账号，且是静默的。
func (a *App) handleAuthParse(request []byte) ([]byte, error) {
	var rpc authParseRPCRequest
	if errDecode := decodeRequest(request, &rpc); errDecode != nil {
		return nil, core.NewPluginError("invalid_request", errDecode.Error(), http.StatusBadRequest)
	}
	if len(rpc.RawJSON) == 0 {
		return core.OKEnvelope(pluginapi.AuthParseResponse{Handled: false})
	}

	var raw map[string]any
	if errUnmarshal := json.Unmarshal(rpc.RawJSON, &raw); errUnmarshal != nil {
		// 非 JSON 的凭证文件不归本插件处理。
		return core.OKEnvelope(pluginapi.AuthParseResponse{Handled: false})
	}

	vendor, okVendor := a.registry.Resolve(rpc.FileName, rpc.Provider, raw)
	if !okVendor {
		return core.OKEnvelope(pluginapi.AuthParseResponse{Handled: false})
	}

	credential, errCredential := vendor.Parse(rpc.RawJSON, rpc.FileName)
	if errCredential != nil {
		return nil, core.NewPluginError("credential_invalid", errCredential.Error(), http.StatusUnprocessableEntity)
	}

	logger.Info("已解析授权 %s（供应商=%s）",
		core.FirstNonEmpty(credential.LabelValue(), rpc.FileName, rpc.Path), vendor.ID())

	auth, errAuth := buildAuthDataFor(vendor, credential, rpc.FileName, rpc.RawJSON)
	if errAuth != nil {
		return nil, errAuth
	}
	return core.OKEnvelope(pluginapi.AuthParseResponse{Handled: true, Auth: auth})
}

// buildAuthDataFor 构造宿主契约的凭证记录（供应商无关）。
//
// fileName 由调用方决定：
//   - auth.parse 用宿主传来的原文件名（不重命名用户已有的文件）；
//   - auth.login.poll 用 core.FileNameFor 生成的 <vendor>-<uid>.json。
func buildAuthDataFor(vendor core.Vendor, credential *core.Credential, fileName string, storageJSON []byte) (pluginapi.AuthData, error) {
	id := strings.TrimSuffix(fileName, ".json")
	if id == "" {
		// 兜底用账号身份（文件名）；上游 UID 不是身份标识，不该出现在这里。
		id = credential.FileIDValue()
	}
	storage, errStorage := ensureStorageVendor(storageJSON, vendor)
	if errStorage != nil {
		return pluginapi.AuthData{}, errStorage
	}
	// 回给宿主的 StorageJSON 与写盘/写下一次续期必须一致：宿主要以它为准
	// 保存时，未归一的 uid 会再次派生出第二条账号（见 hostbridge.AlignCredentialUID）。
	storage = hostbridge.AlignCredentialUID(storage, fileName)
	return pluginapi.AuthData{
		Provider:    providerKey,
		ID:          id,
		FileName:    fileName,
		Label:       credential.LabelValue(),
		StorageJSON: storage,
		Metadata:    credentialMetadata(credential, vendor.ID()),
		Attributes:  credentialAttributes(credential, vendor.ID()),
		// 让宿主在启动后不久就驱动一次刷新校验。
		NextRefreshAfter: time.Now().Add(authRefreshInterval),
	}, nil
}

// 参与续期的原件只能改写已知键，不能让未知数值经 float64 往返。
func ensureStorageVendor(raw []byte, v core.Vendor) ([]byte, error) {
	if _, ok := core.As[core.RenewalProvider](v); !ok {
		return ensureVendorField(raw, v.ID())
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil || doc == nil {
		return nil, core.ErrRenewalSave
	}
	var id string
	if json.Unmarshal(doc[core.VendorKey], &id) == nil && strings.EqualFold(strings.TrimSpace(id), v.ID()) {
		return raw, nil
	}
	doc[core.VendorKey], _ = json.Marshal(v.ID())
	return json.MarshalIndent(doc, "", "  ")
}

// ensureVendorField 保证凭证 JSON 里带 vendor 字段。
//
// 这是供应商归属的**最强证据**：文件名可能被用户改掉，而 vendor 字段是
// 插件自己写进去的。缺了它，用户改名后的凭证只能靠内容嗅探归属，
// 对结构相似的供应商（WorkBuddy 与 Qoder 都有 token 字段）不可靠。
func ensureVendorField(storageJSON []byte, vendorID string) ([]byte, error) {
	if len(storageJSON) == 0 {
		return storageJSON, nil
	}
	var payload map[string]any
	if errUnmarshal := json.Unmarshal(storageJSON, &payload); errUnmarshal != nil {
		// 解析不了就原样返回：凭证内容由供应商负责，这里不强改。
		return storageJSON, nil
	}
	if existing, okExisting := payload[core.VendorKey].(string); okExisting &&
		strings.EqualFold(strings.TrimSpace(existing), vendorID) {
		return storageJSON, nil
	}
	payload[core.VendorKey] = vendorID
	merged, errMarshal := json.MarshalIndent(payload, "", "  ")
	if errMarshal != nil {
		return nil, fmt.Errorf("encode vendor field: %w", errMarshal)
	}
	return merged, nil
}

// credentialMetadata 是回给宿主的可变元数据。
//
// refresh_token 必须在这里（见文件头注释）；token 本身绝不回传。
func credentialMetadata(credential *core.Credential, vendorID string) map[string]any {
	metadata := map[string]any{
		core.VendorKey: vendorID,
		"realm":        credential.RegionValue(),
	}
	if uid := credential.FileIDValue(); uid != "" {
		metadata["uid"] = uid
	}
	if label := credential.LabelValue(); label != "" {
		metadata["nickname"] = label
	}
	if refreshToken := credential.RefreshTokenValue(); refreshToken != "" {
		metadata["refresh_token"] = refreshToken
		metadata["auth_mode"] = "oauth"
	}
	if expiresAt := credential.ExpiresAtValue(); expiresAt > 0 {
		metadata["expires_at"] = expiresAt
	}
	return metadata
}

// credentialAttributes 是回给宿主的不可变属性（不含任何凭证材料）。
func credentialAttributes(credential *core.Credential, vendorID string) map[string]string {
	attributes := map[string]string{
		core.VendorKey: vendorID,
		"realm":        credential.RegionValue(),
	}
	if uid := credential.FileIDValue(); uid != "" {
		attributes["uid"] = uid
	}
	if label := credential.LabelValue(); label != "" {
		attributes["nickname"] = label
	}
	if credential.RefreshTokenValue() != "" {
		attributes["auth_mode"] = "oauth"
	}
	return attributes
}

// handleAuthRefresh 校验凭证并在必要时刷新。
//
// 刷新逻辑**交给凭证所属的供应商**：各家的续期链路差异很大
// （WorkBuddy 是 X-Refresh-Token 换 token，Qoder 是 jobToken 交换），
// 共性只有「凭证失效要报错、抖动要保留、成功要写回」这三条处置策略。
//
// 错误分三类处置：
//   - 凭证确实失效（401/403）→ 返回错误，让宿主把该账号标记为坏；
//   - 上游抖动/未知错误 → 保留原凭证并给一个较短的下次刷新时间（不误伤账号）；
//   - 成功 → 若上游轮换了 token，把新凭证写回。
func (a *App) handleAuthRefresh(request []byte) ([]byte, error) {
	var rpc authRefreshRPCRequest
	if errDecode := decodeRequest(request, &rpc); errDecode != nil {
		return nil, core.NewPluginError("invalid_request", errDecode.Error(), http.StatusBadRequest)
	}
	ctx, cancel := context.WithTimeout(hostbridge.WithCallbackID(context.Background(), rpc.HostCallbackID), authRefreshHTTPTimeout)
	defer cancel()

	credential, errCredential := a.resolveCredential(ctx, rpc.HostCallbackID, rpc.StorageJSON, rpc.AuthID, rpc.Attributes, true)
	if errCredential != nil {
		return nil, core.NewPluginError("credential_missing", errCredential.Error(), http.StatusUnauthorized)
	}
	vendor, okVendor := a.registry.ByID(credential.VendorIDValue())
	if !okVendor {
		return nil, core.NewPluginError("credential_missing",
			"credential has no resolvable vendor", http.StatusUnauthorized)
	}

	if provider, ok := core.As[core.RenewalProvider](vendor); ok {
		return a.refreshWithHost(ctx, rpc, vendor, provider.Renewals(), credential)
	}
	updated, refreshed, errRefresh := core.RefreshVendor(vendor, ctx, credential)
	if errRefresh != nil {
		if isCredentialRejected(errRefresh) {
			logger.Error("%s 的授权刷新被拒绝：%v", rpc.AuthID, errRefresh)
			return nil, core.ToPluginError(errRefresh)
		}
		// 抖动或未知错误：保留原凭证，稍后重试。
		logger.Debug("%s 的授权刷新延后：%v", rpc.AuthID, errRefresh)
		auth, errData := a.refreshedAuthData(rpc, rpc.StorageJSON, credential)
		if errData != nil {
			return nil, errData
		}
		return core.OKEnvelope(pluginapi.AuthRefreshResponse{
			Auth:             auth,
			NextRefreshAfter: time.Now().Add(authRefreshRetryAfter),
		})
	}

	// 上游没下发新令牌时不重写文件：否则 mtime 会无意义地变动，
	// 用户无法从文件时间判断账号是否真的续期过。
	storage := rpc.StorageJSON
	if refreshed {
		if merged, errStorage := mergeVendorStorage(rpc.StorageJSON, updated, vendor); errStorage == nil {
			storage = merged
		}
	}
	logger.Info("%s 授权刷新成功（供应商=%s 已刷新=%t）", rpc.AuthID, vendor.ID(), refreshed)
	auth, errData := a.refreshedAuthData(rpc, storage, updated)
	if errData != nil {
		return nil, errData
	}
	return core.OKEnvelope(pluginapi.AuthRefreshResponse{
		Auth:             auth,
		NextRefreshAfter: time.Now().Add(authRefreshInterval),
	})
}

// refreshWithHost 的首发交付在 Do 的提交区完成，等待者必须在各自交付时重新构包。
func (a *App) refreshWithHost(ctx context.Context, rpc authRefreshRPCRequest, v core.Vendor, r *core.Renewals, before *core.Credential) ([]byte, error) {
	if before.FileIDValue() == "" || rpc.AuthID == "" {
		return nil, core.ErrRenewalStale
	}
	prior, ready := r.Current(before)
	var original renewalRecord
	if ready {
		var err error
		original, err = a.renewalOriginal(ctx, rpc.HostCallbackID, rpc.AuthID, before)
		if err != nil {
			return nil, err
		}
	}
	var data []byte
	res, err := r.Do(ctx, v, before, core.RenewalHost, func(next core.RenewalResult) (core.SaveOutcome, error) {
		if next.Changed {
			a.pool.InvalidateAccount(before.FileIDValue())
		}
		var buildErr error
		data, buildErr = a.renewalResponse(ctx, rpc, v, next, authRefreshInterval, before, original.host, original.disk)
		if buildErr != nil {
			return core.SaveOutcome{Hot: core.SaveFailed, Disk: core.SaveNA}, buildErr
		}
		return core.SaveOutcome{Hot: core.SaveHandedOff, Disk: core.SaveNA}, nil
	})
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err == nil && !res.Reused:
		return data, nil
	case err == nil || errors.Is(err, core.ErrRenewalSave) && res.Reused && res.Source != core.RenewalHost:
		// 保活落盘异常不撤销已经换取的新值；交付给宿主不冒充插件已保存。
		return a.deliverRenewal(ctx, rpc, v, res)
	case isCredentialRejected(err):
		return nil, core.ToPluginError(err)
	case errors.Is(err, core.ErrRenewalStale) || res.Credential != nil:
		return nil, err
	default:
		// 上游暂时失败：保留原延后策略，但不能把过时的请求原件退给宿主。
		return a.deliverAfter(ctx, rpc, v, prior, authRefreshRetryAfter)
	}
}

func (a *App) deliverRenewal(ctx context.Context, rpc authRefreshRPCRequest, v core.Vendor, res core.RenewalResult) ([]byte, error) {
	return a.deliverAfter(ctx, rpc, v, res, authRefreshInterval)
}

func (a *App) deliverAfter(ctx context.Context, rpc authRefreshRPCRequest, v core.Vendor, res core.RenewalResult, delay time.Duration) ([]byte, error) {
	r := a.renewals(res.Credential)
	if r == nil || res.Credential.VendorIDValue() != v.ID() {
		return nil, core.ErrRenewalStale
	}
	var data []byte
	err := r.Deliver(ctx, res.Credential.FileIDValue(), res.Ticket, func(current core.RenewalResult) error {
		var err error
		data, err = a.renewalResponse(ctx, rpc, v, current, delay)
		return err
	})
	return data, err
}

// 调用者已持本账号提交权，不能再经账号池的缓存回填路径取得同一个锁。
func (a *App) renewalResponse(ctx context.Context, rpc authRefreshRPCRequest, v core.Vendor, current core.RenewalResult, delay time.Duration, known ...*core.Credential) ([]byte, error) {
	original, err := a.renewalOriginal(ctx, rpc.HostCallbackID, rpc.AuthID, current.Credential, known...)
	if err != nil {
		return nil, err
	}
	storage := original.raw
	if current.Changed || !auth.SameSnapshot(original.host, current.Credential) {
		storage, err = mergeVendorStorage(storage, current.Credential, v)
		if err != nil {
			return nil, core.ErrRenewalSave
		}
	}
	record, err := a.refreshedAuthData(rpc, storage, current.Credential)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return core.OKEnvelope(pluginapi.AuthRefreshResponse{Auth: record, NextRefreshAfter: time.Now().Add(delay)})
}

// mergeVendorStorage 把刷新后的凭证合并回原始 StorageJSON。
//
// 合并逻辑**交给供应商自己**（经 core.StorageMerger 可选接口）：各家的 JSON
// 结构不同（WorkBuddy 是嵌套的 auth/account，Qoder 是扁平字段，Cline 是平铺的
// accessToken/refreshToken），通用合并会把顶层字段写乱。
//
// 供应商没实现该接口时原样返回：宁可不动，也不要用错误的结构覆盖用户文件。
// 合并后补 vendor 字段，保证供应商归属始终可判定。
func mergeVendorStorage(original []byte, credential *core.Credential, vendor core.Vendor) ([]byte, error) {
	merger, okMerger := vendor.(core.StorageMerger)
	if !okMerger {
		return original, nil
	}
	merged, errMerge := merger.MergeStorageJSON(original, credential)
	if errMerge != nil {
		return nil, errMerge
	}
	return ensureStorageVendor(merged, vendor)
}

// refreshedAuthData 在刷新后重建凭证记录，保留宿主侧的既有字段。
//
// 供应商取自凭证自身的 vendor 字段/区域（刷新场景下凭证已存在，
// 归属必然可判定），因此不需要调用方再传。
func (a *App) refreshedAuthData(rpc authRefreshRPCRequest, storageJSON []byte, credential *core.Credential) (pluginapi.AuthData, error) {
	vendor, okVendor := a.registry.ByID(credential.VendorIDValue())
	if !okVendor {
		return pluginapi.AuthData{}, fmt.Errorf("unknown vendor %q", credential.VendorIDValue())
	}
	data, errData := buildAuthDataFor(vendor, credential, rpc.AuthID, storageJSON)
	if errData != nil {
		return pluginapi.AuthData{}, errData
	}
	// 保留宿主传入的标识字段，避免因插件重建而丢失。
	if strings.TrimSpace(rpc.AuthID) != "" {
		data.ID = rpc.AuthID
	}
	return data, nil
}

// isCredentialRejected 报告错误是否表示凭证真的失效。
//
// 判断依据是供应商分类后的 HTTP 状态码（401/403 凭证失效、402 额度耗尽），
// 因此对全部供应商生效，而不是只认 WorkBuddy 的错误类型。
func isCredentialRejected(err error) bool {
	var upstream core.UpstreamError
	if !errors.As(err, &upstream) {
		return false
	}
	switch upstream.HTTPStatus() {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusPaymentRequired:
		return true
	}
	return false
}

// credentialCacheEntry 是凭证回源查找的缓存项。
type credentialCacheEntry struct {
	credential *core.Credential
	fetchedAt  time.Time
	version    uint64
	ticket     core.RenewalTicket
}

// credentialForAuth 取回某个账号的凭证。
//
// 优先用宿主随请求发来的 StorageJSON（最准），缺失时按 auth_index 回源。
//
// **必须支持回源**：宿主的管理端额度路由只发 AuthIndex/AuthID +
// Metadata/Attributes，**不发 StorageJSON**；而插件设计上又不把 token 放进
// metadata/attributes，因此只认 StorageJSON 会把额度查询误报成「凭证缺失」。
//
// 供应商归属由凭证自身决定（vendor 字段 → 文件名 → 内容嗅探），
// 因此这里不需要调用方指定供应商，新增供应商也不必改本函数。
func (a *App) credentialForAuth(ctx context.Context, callbackID string, storageJSON []byte, authID string, attributes map[string]string) (*core.Credential, error) {
	return a.resolveCredential(ctx, callbackID, storageJSON, authID, attributes, false)
}

func (a *App) resolveCredential(ctx context.Context, callbackID string, storageJSON []byte, authID string, attributes map[string]string, forRefresh bool) (*core.Credential, error) {
	id := strings.TrimSpace(authID)
	var credential *core.Credential
	if len(storageJSON) > 0 {
		credential, _ = a.registry.ParseCredential(storageJSON, id, attributes)
	}
	inline := credential != nil
	if inline && (id == "" || auth.IsPoolLookup(ctx)) {
		return credential, nil
	}
	var version uint64
	if !inline && id != "" {
		if a.pool != nil {
			version = a.pool.ReadVersion()
		}
		credential, _ = a.cachedCredential(id)
		if credential == nil {
			raw, err := hostbridge.FetchAuthJSON(ctx, callbackID, id, a.registry)
			if err == nil && len(raw) > 0 {
				credential, _ = a.registry.ParseCredential(raw, id, attributes)
			}
			if credential != nil && a.renewals(credential) == nil {
				a.storeCredential(id, credential)
			}
		}
	}
	if credential == nil {
		return nil, fmt.Errorf("credential is not available for auth %s", authID)
	}
	r := a.renewals(credential)
	if r == nil {
		return credential, nil
	}
	entry, err := a.pool.FindAccount(ctx, callbackID, id)
	if err != nil {
		// 没有可验证的账号身份时，允许请求携带的独立凭证用于对话，不入共享槽。
		if inline && !errors.Is(err, core.ErrRenewalStale) {
			credential.SetFileID("")
			return credential, nil
		}
		return nil, err
	}
	fileID := hostbridge.AccountIdentity(entry)
	if inline {
		credential.SetFileID(fileID)
		if _, ok := r.Current(credential); ok && core.FileIDFromFileName(id) == fileID {
			return credential, nil
		}
	}
	account, err := a.pool.ReadAccount(ctx, callbackID, entry, credential.VendorIDValue(), credential)
	if err != nil {
		return nil, err
	}
	// 仅供 Do 判代、入队，不能拿这个值直接发请求或回填缓存。
	// 提交期间 Current 故意不可见，此时等待写锁再入队会漏掉未轮换的在途结果。
	if forRefresh {
		if inline {
			return credential, nil
		}
		return account.Credential, nil
	}
	if inline {
		if _, ok := r.Current(credential); !ok {
			return nil, core.ErrRenewalStale
		}
		return credential, nil
	}
	// 索引可能重用；不能给缓存中的对象改 FileID，也不能把旧请求改签为新一代。
	if !a.pool.ReadValid(fileID, version) {
		return nil, core.ErrRenewalStale
	}
	credential, ok := a.registry.ParseCredential(account.RawJSON, fileID, attributes)
	if !ok {
		return nil, core.ErrRenewalStale
	}
	observed, ok := r.Current(credential)
	if !ok {
		return nil, core.ErrRenewalStale
	}
	if auth.SameSnapshot(credential, observed.Credential) {
		err = r.Deliver(ctx, fileID, observed.Ticket, func(current core.RenewalResult) error {
			if current.Ticket == observed.Ticket && a.pool.ReadValid(fileID, version) {
				a.credentialMu.Lock()
				a.credentialCache[id] = credentialCacheEntry{credential: credential, fetchedAt: time.Now(), version: version, ticket: observed.Ticket}
				a.credentialMu.Unlock()
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return credential, nil
}

func (a *App) renewals(c *core.Credential) *core.Renewals {
	if a.registry != nil && c != nil {
		v, _ := a.registry.ByID(c.VendorIDValue())
		if provider, ok := core.As[core.RenewalProvider](v); ok {
			return provider.Renewals()
		}
	}
	return nil
}

func (a *App) cachedCredential(authID string) (*core.Credential, bool) {
	a.credentialMu.Lock()
	entry, okEntry := a.credentialCache[authID]
	a.credentialMu.Unlock()
	if !okEntry || time.Since(entry.fetchedAt) > credentialCacheTTL {
		return nil, false
	}
	if r := a.renewals(entry.credential); r != nil {
		current, ok := r.Current(entry.credential)
		if !ok || current.Ticket != entry.ticket || !a.pool.ReadValid(entry.credential.FileIDValue(), entry.version) {
			a.credentialMu.Lock()
			if a.credentialCache[authID] == entry {
				delete(a.credentialCache, authID)
			}
			a.credentialMu.Unlock()
			return nil, false
		}
	}
	return entry.credential, true
}

func (a *App) storeCredential(authID string, credential *core.Credential) {
	a.credentialMu.Lock()
	defer a.credentialMu.Unlock()
	a.credentialCache[authID] = credentialCacheEntry{credential: credential, fetchedAt: time.Now()}
}

// resolveVendorCredential 取回凭证并解析出它所属的供应商。
//
// 把「取凭证」与「定供应商」合成一步：几乎所有 ABI 处理器都需要这一对，
// 分开写会到处重复 VendorByID + 错误处理。
func (a *App) resolveVendorCredential(ctx context.Context, callbackID string, storageJSON []byte, authID string, attributes map[string]string) (*core.Credential, core.Vendor, error) {
	credential, errCredential := a.credentialForAuth(ctx, callbackID, storageJSON, authID, attributes)
	if errCredential != nil {
		return nil, nil, core.NewPluginError("credential_missing", errCredential.Error(), http.StatusUnauthorized)
	}
	vendor, okVendor := a.registry.ByID(credential.VendorIDValue())
	if !okVendor {
		return nil, nil, core.NewPluginError("credential_missing",
			"credential has no resolvable vendor", http.StatusUnauthorized)
	}
	return credential, vendor, nil
}

// ---- 登录分发（原 auth_login.go） ----

const (
	// loginHTTPTimeout 是单次登录相关请求的上限。
	loginHTTPTimeout = 30 * time.Second
)

// loginStartRPCRequest 与宿主的 auth.login.start 请求对齐。
type loginStartRPCRequest struct {
	pluginapi.AuthLoginStartRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

// loginPollRPCRequest 与宿主的 auth.login.poll 请求对齐。
type loginPollRPCRequest struct {
	pluginapi.AuthLoginPollRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

// handleAuthLoginStart 开始一次登录，返回用户需要打开的授权链接。
//
// 登录协议由供应商实现，根层只做供应商路由与区域开关校验。
func (a *App) handleAuthLoginStart(request []byte) ([]byte, error) {
	var rpc loginStartRPCRequest
	if errDecode := decodeRequest(request, &rpc); errDecode != nil {
		return nil, core.NewPluginError("invalid_request", errDecode.Error(), http.StatusBadRequest)
	}
	vendor, errVendor := a.vendorForLogin(rpc.Metadata)
	if errVendor != nil {
		return nil, errVendor
	}

	ctx, cancel := context.WithTimeout(hostbridge.WithCallbackID(context.Background(), rpc.HostCallbackID), loginHTTPTimeout)
	defer cancel()

	response, errStart := a.startVendorLogin(ctx, vendor, rpc.Metadata)
	if errStart != nil {
		return nil, errStart
	}
	logger.Info("已发起登录（供应商=%s）", vendor.ID())
	return core.OKEnvelope(response)
}

// StartLogin 发起一次供应商登录（控制台页面路径）。
//
// 与宿主 <provider>-auth-url 的调用共用 startVendorLogin，差别只在入口：
// 页面路径要能拿到供应商给出的可读错误（例如「滑块验证过期了，重拖一次」），
// 所以由插件自己的管理路由承接，而不是绕宿主那条只会回 500 的转发路径。
func (a *App) StartLogin(ctx context.Context, vendorID string, metadata map[string]any) (*pluginapi.AuthLoginStartResponse, error) {
	vendor, okVendor := a.registry.ByID(strings.TrimSpace(vendorID))
	if !okVendor {
		return nil, core.NewPluginError("vendor_not_found", "vendor not found: "+vendorID, http.StatusNotFound)
	}
	if !a.vendorEnabled(vendor) {
		return nil, core.NewPluginError("vendor_disabled",
			fmt.Sprintf("vendor %s is disabled by plugin configuration", vendor.ID()), http.StatusBadRequest)
	}
	response, errStart := a.startVendorLogin(ctx, vendor, metadata)
	if errStart != nil {
		return nil, errStart
	}
	logger.Info("已发起控制台登录（供应商=%s）", vendor.ID())
	return response, nil
}

// LoginCaptchaConfig 取登录前的人机验证控件参数。
func (a *App) LoginCaptchaConfig(ctx context.Context, vendorID string) (core.CaptchaConfig, error) {
	vendor, okVendor := a.registry.ByID(strings.TrimSpace(vendorID))
	if !okVendor {
		return core.CaptchaConfig{}, core.NewPluginError("vendor_not_found", "vendor not found: "+vendorID, http.StatusNotFound)
	}
	if !a.vendorEnabled(vendor) {
		return core.CaptchaConfig{}, core.NewPluginError("vendor_disabled",
			fmt.Sprintf("vendor %s is disabled by plugin configuration", vendor.ID()), http.StatusBadRequest)
	}
	provider, okCaptcha := core.As[core.LoginCaptchaProvider](vendor)
	if !okCaptcha {
		return core.CaptchaConfig{}, core.NewPluginError("captcha_unsupported",
			vendor.Name()+" 的登录不需要页面内人机验证", http.StatusBadRequest)
	}
	config, errConfig := provider.LoginCaptchaConfig(ctx)
	if errConfig != nil {
		return core.CaptchaConfig{}, core.ToPluginError(errConfig)
	}
	return config, nil
}

// startVendorLogin 是两条登录入口（宿主 auth-url / 插件管理路由）的共同实现。
//
// 供应商标识由这里统一注入：宿主靠 metadata.vendor 把登录会话绑定回具体供应商，
// 缺了它宿主拿不到授权链接，页面只会看到「获取授权链接失败」。
func (a *App) startVendorLogin(ctx context.Context, vendor core.Vendor, metadata map[string]any) (*pluginapi.AuthLoginStartResponse, error) {
	login, okLogin := core.As[core.LoginProvider](vendor)
	if !okLogin {
		return nil, core.LoginUnsupported(vendor)
	}
	if errLimit := a.pool.CheckVendorLimit(ctx, hostbridge.CallbackID(ctx), vendor, ""); errLimit != nil {
		return nil, errLimit
	}
	response, errStart := login.LoginStart(ctx, metadata)
	if errStart != nil {
		return nil, core.ToPluginError(errStart)
	}
	if response != nil {
		if response.Metadata == nil {
			response.Metadata = map[string]any{}
		}
		response.Metadata[core.VendorKey] = vendor.ID()
		response.Metadata["region"] = vendor.Region()
	}
	return response, nil
}

// handleAuthLoginPoll 轮询一次登录状态。
//
// 会话状态由供应商自己持有（各自的 state 结构不同），根层不参与。
func (a *App) handleAuthLoginPoll(request []byte) ([]byte, error) {
	var rpc loginPollRPCRequest
	if errDecode := decodeRequest(request, &rpc); errDecode != nil {
		return nil, core.NewPluginError("invalid_request", errDecode.Error(), http.StatusBadRequest)
	}
	sessionID := strings.TrimSpace(rpc.State)
	if sessionID == "" {
		return nil, core.NewPluginError("invalid_request", "login state is required", http.StatusBadRequest)
	}
	vendor, errVendor := a.vendorForLoginSession(sessionID)
	if errVendor != nil {
		return nil, errVendor
	}

	ctx, cancel := context.WithTimeout(hostbridge.WithCallbackID(context.Background(), rpc.HostCallbackID), loginHTTPTimeout)
	defer cancel()

	login, okLogin := core.As[core.LoginProvider](vendor)
	if !okLogin {
		return nil, core.LoginUnsupported(vendor)
	}
	response, errPoll := login.LoginPoll(ctx, sessionID)
	if errPoll != nil {
		return nil, core.ToPluginError(errPoll)
	}
	if response != nil && response.Status == pluginapi.AuthLoginStatusSuccess {
		if errLimit := a.pool.CheckVendorLimit(ctx, rpc.HostCallbackID, vendor, response.Auth.FileName); errLimit != nil {
			return core.OKEnvelope(&pluginapi.AuthLoginPollResponse{
				Status:  pluginapi.AuthLoginStatusError,
				Message: errLimit.Error(),
			})
		}
		if provider, ok := core.As[core.RenewalProvider](vendor); ok {
			credential, err := vendor.Parse(response.Auth.StorageJSON, response.Auth.FileName)
			if err != nil {
				return nil, err
			}
			id := credential.FileIDValue()
			r := provider.Renewals()
			if err = r.WithWrite(ctx, id, func() error {
				if r.Bind(credential) == 0 {
					return core.ErrRenewalStale
				}
				r.Events(credential).Record(core.SafeEvent{Stage: "authorization", Reason: "success"})
				a.pool.InvalidateAccount(id)
				return nil
			}); err != nil {
				return nil, err
			}
		}
	}
	return core.OKEnvelope(response)
}

// vendorForLogin 从登录请求的 Metadata 解析目标供应商。
//
// 控制台页把用户选的供应商标识放在 Metadata 的 vendor 字段里；
// 缺失时回落到配置里启用的第一个供应商（兼容旧版页面只传 realm 的情况）。
func (a *App) vendorForLogin(metadata map[string]any) (core.Vendor, error) {
	if metadata != nil {
		if rawVendor, okVendor := metadata[core.VendorKey].(string); okVendor {
			vendor, okLookup := a.registry.ByID(rawVendor)
			if !okLookup {
				return nil, core.NewPluginError("invalid_request",
					fmt.Sprintf("unknown vendor %q", rawVendor), http.StatusBadRequest)
			}
			if !a.vendorEnabled(vendor) {
				return nil, core.NewPluginError("vendor_disabled",
					fmt.Sprintf("vendor %s is disabled by plugin configuration", vendor.ID()), http.StatusBadRequest)
			}
			return vendor, nil
		}
		// 旧版页面只传 realm：按区域找第一个匹配的供应商。
		if rawRegion, okRegion := metadata["region"].(string); okRegion && strings.TrimSpace(rawRegion) != "" {
			if vendor, okFind := a.firstVendorForRegion(rawRegion); okFind {
				return vendor, nil
			}
		}
	}
	if vendor, okDefault := a.firstEnabledVendor(); okDefault {
		return vendor, nil
	}
	return nil, core.NewPluginError("vendor_disabled", "no vendor is enabled by plugin configuration", http.StatusBadRequest)
}

// vendorForLoginSession 按登录会话找供应商。
//
// 两条归属路径：先查公共会话登记表（core.LoginSessions）；查不到再逐个问
// 供应商「这个会话是不是你的」（core.LoginSessionOwner）。
//
// 第二条是 Trae 家族的前提：它们把会话存在自己的 SessionStore（回调监听要
// 求实例隔离），没有登记进公共表。少了这条自证，Trae 的登录轮询一律被判成
// 「会话不存在」，用户在控制台看到的却是「授权失败：登录会话不存在或已过期」。
// 这里仍然不按 session id 前缀猜供应商——前缀猜错会把会话路由给别家。
func (a *App) vendorForLoginSession(sessionID string) (core.Vendor, error) {
	if vendorID, okOwns := a.logins.Owns(sessionID); okOwns {
		if vendor, okVendor := a.registry.ByID(vendorID); okVendor {
			return vendor, nil
		}
	}
	for _, vendor := range a.registry.Vendors() {
		owner, okOwner := core.As[core.LoginSessionOwner](vendor)
		if okOwner && owner.OwnsLoginSession(sessionID) {
			return vendor, nil
		}
	}
	return nil, core.NewPluginError("session_not_found", "登录会话不存在或已过期，请重新发起登录", http.StatusNotFound)
}

// SendLoginSMS 发送短信验证码（vendorID 定位实现 SMSLoginProvider 的实例）。
func (a *App) SendLoginSMS(ctx context.Context, vendorID, phone string) (string, error) {
	vendor, okVendor := a.registry.ByID(vendorID)
	if !okVendor {
		return "", core.NewPluginError("vendor_not_found", "vendor not found: "+vendorID, http.StatusNotFound)
	}
	sender, okSMS := core.As[core.SMSLoginProvider](vendor)
	if !okSMS {
		return "", core.NewPluginError("sms_unsupported", vendor.Name()+" 不支持手机验证码登录", http.StatusBadRequest)
	}
	callbackID := hostbridge.CallbackID(ctx)
	if errLimit := a.pool.CheckVendorLimit(ctx, callbackID, vendor, ""); errLimit != nil {
		return "", errLimit
	}
	sessionKey, errSend := sender.SendLoginCode(ctx, phone)
	if errSend != nil {
		return "", core.ToPluginError(errSend)
	}
	return sessionKey, nil
}

// VerifyLoginSMS 用短信验证码完成登录并返回落盘凭证 JSON。
func (a *App) VerifyLoginSMS(ctx context.Context, vendorID, sessionKey, phone, code string) (string, string, string, error) {
	vendor, okVendor := a.registry.ByID(vendorID)
	if !okVendor {
		return "", "", "", core.NewPluginError("vendor_not_found", "vendor not found: "+vendorID, http.StatusNotFound)
	}
	sender, okSMS := core.As[core.SMSLoginProvider](vendor)
	if !okSMS {
		return "", "", "", core.NewPluginError("sms_unsupported", vendor.Name()+" 不支持手机验证码登录", http.StatusBadRequest)
	}
	storageJSON, label, errVerify := sender.VerifyLoginCode(ctx, sessionKey, phone, code)
	if errVerify != nil {
		return "", "", "", core.ToPluginError(errVerify)
	}
	// 文件名按账号身份生成：UID → 展示名 → 凭证指纹（core.FileNameFor 的兜底）。
	// 展示名会重复、也会为空，单拿它当文件名正是「第二个账号覆盖第一个」的成因
	// （#55）；指纹还需要 access token 作种子，这里一并交给 FileNameFor。
	identifier, token := label, ""
	if credential, errParse := vendor.Parse(storageJSON, ""); errParse == nil {
		identifier = core.FirstNonEmpty(credential.UIDValue(), label)
		token = credential.TokenValue()
	}
	fileName := core.FileNameFor(vendor.ID(), identifier, token)
	return fileName, label, string(storageJSON), nil
}

// SubmitLoginCallback 处理控制台粘贴回来的 localhost 回调链接。
//
// 只有实现 core.CallbackSubmitter 的供应商支持（Trae 家族与 CodeArts）：上游
// 只认 localhost 回调，插件与浏览器不在同一台机器时那条回调永远到不了，
// 用户把浏览器停住的整条链接粘回来，插件就地解析完成登录。
func (a *App) SubmitLoginCallback(ctx context.Context, state, rawURL string) (*core.CallbackSubmitResult, error) {
	sessionID := strings.TrimSpace(state)
	if sessionID == "" {
		return nil, core.NewPluginError("invalid_request", "缺少登录会话 state，请重新发起登录", http.StatusBadRequest)
	}
	vendor, errVendor := a.vendorForLoginSession(sessionID)
	if errVendor != nil {
		return nil, errVendor
	}
	submitter, okSubmit := core.As[core.CallbackSubmitter](vendor)
	if !okSubmit {
		return nil, core.NewPluginError("callback_unsupported",
			vendor.Name()+" 的登录不依赖本机回调，无需粘贴回调链接", http.StatusBadRequest)
	}

	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, core.NewPluginError("invalid_request", "请粘贴浏览器地址栏里的完整回调链接", http.StatusBadRequest)
	}

	callbackID := hostbridge.CallbackID(ctx)
	if errLimit := a.pool.CheckVendorLimit(ctx, callbackID, vendor, ""); errLimit != nil {
		return nil, errLimit
	}
	result, errSubmit := submitter.SubmitCallback(ctx, sessionID, trimmed)
	if errSubmit != nil {
		return nil, core.ToPluginError(errSubmit)
	}
	if result == nil {
		return nil, core.NewPluginError("login_failed", "回调处理失败，请重新发起登录", http.StatusInternalServerError)
	}
	if result.Status == pluginapi.AuthLoginStatusSuccess {
		if errLimit := a.pool.CheckVendorLimit(ctx, callbackID, vendor, result.Auth.FileName); errLimit != nil {
			return nil, errLimit
		}
	}
	return result, nil
}

// vendorEnabled 报告供应商的区域是否被配置启用。
func (a *App) vendorEnabled(vendor core.Vendor) bool {
	return core.RealmEnabled(a.Config().EnabledRealms, vendor.Region())
}

// firstEnabledVendor 返回配置里第一个启用的供应商。
func (a *App) firstEnabledVendor() (core.Vendor, bool) {
	for _, vendor := range a.registry.Vendors() {
		if a.vendorEnabled(vendor) {
			return vendor, true
		}
	}
	return nil, false
}

// firstVendorForRegion 返回某个区域第一个启用的供应商。
func (a *App) firstVendorForRegion(region string) (core.Vendor, bool) {
	normalized := strings.ToLower(strings.TrimSpace(region))
	for _, vendor := range a.registry.Vendors() {
		if vendor.Region() == normalized && a.vendorEnabled(vendor) {
			return vendor, true
		}
	}
	return nil, false
}

// ---- 凭证写回（原 credentials.go） ----

// 宿主可能已经接收新凭证，而文件仍是同一授权的旧代。只在换取前确认归属；
// 提交中 Current 不公开 pending，故需用这次已核实的快照复核，而不是重新 Bind。
func (a *App) confirmRenewalDisk(item auth.Account) *core.Credential {
	path := core.FirstNonEmpty(item.FilePath, item.Entry.Path)
	r := a.renewals(item.Credential)
	if path == "" || r == nil {
		return nil
	}
	current, ok := r.Current(item.Credential)
	if !ok {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	disk, ok := a.registry.ParseCredential(raw, item.Credential.FileIDValue(), nil)
	if !ok {
		return nil
	}
	if observed, ok := r.Current(disk); ok && observed.Ticket == current.Ticket {
		return disk
	}
	return nil
}

type renewalRecord struct {
	entry       core.HostAuth
	path        string
	raw, onDisk []byte
	host, disk  *core.Credential
}

// 从宿主和物理文件直接复核，不走缓存、不建立新授权，也不重入写入闸。
func (a *App) renewalOriginal(ctx context.Context, callbackID, lookup string, target *core.Credential, known ...*core.Credential) (renewalRecord, error) {
	var rec renewalRecord
	if err := ctx.Err(); err != nil {
		return rec, err
	}
	id := target.FileIDValue()
	entry, err := a.pool.FindAccount(ctx, callbackID, lookup)
	if err != nil || id == "" || hostbridge.AccountIdentity(entry) != id {
		return rec, core.ErrRenewalStale
	}
	rec.entry = entry
	raw, path, _ := hostbridge.AuthJSONAndPath(ctx, callbackID, entry.AuthIndex)
	rec.path = core.FirstNonEmpty(path, entry.Path)
	if rec.path != "" {
		info, err := os.Lstat(rec.path)
		if err != nil || !info.Mode().IsRegular() || !strings.EqualFold(core.FileIDFromFileName(filepath.Base(rec.path)), id) || (entry.Path != "" && entry.Path != rec.path) {
			return rec, core.ErrRenewalStale
		}
		if rec.onDisk, err = os.ReadFile(rec.path); err != nil {
			return rec, core.ErrRenewalStale
		}
		if len(raw) == 0 {
			raw = rec.onDisk
		}
	}
	parse := func(data []byte) *core.Credential {
		c, ok := a.registry.ParseCredential(data, id, nil)
		if !ok || c.VendorIDValue() != target.VendorIDValue() || c.RegionValue() != target.RegionValue() {
			return nil
		}
		if auth.SameSnapshot(c, target) {
			return c
		}
		for _, previous := range known {
			if auth.SameSnapshot(c, previous) {
				return c
			}
		}
		if r := a.renewals(target); r != nil {
			if _, ok := r.Current(c); ok {
				return c
			}
		}
		return nil
	}
	rec.raw, rec.host = raw, parse(raw)
	if rec.path != "" {
		rec.disk = parse(rec.onDisk)
		// 宿主仍在用旧原文而磁盘只改了非凭证字段时，以现有文件为底。
		// 不能反过来用落后一代的文件覆盖宿主已更新的授权。
		if auth.SameSnapshot(rec.disk, rec.host) {
			rec.raw = rec.onDisk
		}
	}
	if rec.host == nil || rec.path != "" && rec.disk == nil {
		return rec, core.ErrRenewalStale
	}
	return rec, ctx.Err()
}

func (a *App) saveRenewal(ctx context.Context, callbackID string, item auth.Account, next, disk *core.Credential) core.SaveOutcome {
	out := core.SaveOutcome{Hot: core.SaveSkipped, Disk: core.SaveSkipped}
	id := next.FileIDValue()
	if id == "" || hostbridge.AccountIdentity(item.Entry) != id || ctx.Err() != nil {
		return out
	}
	defer a.pool.InvalidateAccount(id)
	before, ok := a.registry.ParseCredential(item.RawJSON, id, nil)
	if !ok || !auth.SameSnapshot(before, item.Credential) || item.Vendor.ID() != next.VendorIDValue() {
		return out
	}
	read := func() (renewalRecord, error) {
		return a.renewalOriginal(ctx, callbackID, id, next, before, disk)
	}
	original, err := read()
	if err != nil || original.path != core.FirstNonEmpty(item.FilePath, item.Entry.Path) {
		return out
	}
	name := authWriteName(original.entry, original.path)
	if filepath.Base(name) != name || core.FileIDFromFileName(name) != id {
		return out
	}
	payload, err := mergeVendorStorage(original.raw, next, item.Vendor)
	if err != nil || ctx.Err() != nil {
		return out
	}
	payload, err = hostbridge.SaveAuth(callbackID, name, payload)
	out.Hot = core.SaveOK
	if err != nil {
		out.Hot = core.SaveFailed
	}
	if ctx.Err() != nil {
		return out
	}
	out.Disk = core.SaveFailed
	if original.path == "" {
		return out
	}
	// 热更新失败也要独立落盘，且只能使用宿主边界实际对齐过的同一份字节。
	tmp, err := os.CreateTemp(filepath.Dir(original.path), ".renewal-*")
	if err != nil {
		return out
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(payload)
	if closeErr := tmp.Close(); writeErr != nil || closeErr != nil {
		return out
	}
	latest, err := read()
	if ctx.Err() != nil {
		out.Disk = core.SaveSkipped
		return out
	}
	if err != nil || latest.path != original.path || latest.entry.Name != original.entry.Name ||
		!bytes.Equal(latest.onDisk, original.onDisk) && !bytes.Equal(latest.onDisk, payload) {
		return out
	}
	if bytes.Equal(latest.onDisk, payload) || os.Rename(tmp.Name(), original.path) == nil {
		out.Disk = core.SaveOK
	}
	return out
}

// saveRefreshedCredential 把续期后的凭证写回宿主与磁盘。
//
// 写两处是刻意的双保险：
//   - host.auth.save 让宿主热更新内存注册表；
//   - 直接写文件兜住 host.auth.save 不可用的场景。
//
// 两处必须写**同一份**内容：uid 大小写归一由 hostbridge.SaveAuth /
// hostbridge.AlignCredentialUID 统一完成（见那里的说明），这里只负责
// 选对归一的基准名，并把返回的 JSON 原样落盘。
func (a *App) saveRefreshedCredential(ctx context.Context, callbackID string, vendor core.Vendor,
	entry core.HostAuth, original []byte, updated *core.Credential, filePath string) {
	payload, okPayload := refreshedStorageJSON(vendor, original, updated)
	targetPath := filePath
	if targetPath == "" {
		targetPath = entry.Path
	}
	if targetPath == "" {
		return
	}
	name := authWriteName(entry, targetPath)
	if okPayload {
		// SaveAuth 内部做 uid 归一，返回实际写给宿主的 JSON。
		saved, errSave := hostbridge.SaveAuth(callbackID, name, payload)
		if errSave != nil {
			logger.Debug("保活 %s：宿主授权保存失败：%v", entry.Name, errSave)
		}
		payload = saved
	} else {
		// 合并失败也要归一：未归一的凭证同样会被宿主按 uid 再登记一条。
		payload = hostbridge.AlignCredentialUID(payload, name)
	}
	// 临时文件 + rename：凭证文件被宿主 fsnotify 监听，半写状态会让宿主读到一个
	// 截断的 JSON。rename 在同一文件系统内是原子的，宿主只会看到旧版或新版。
	tmp := targetPath + ".tmp"
	if errWrite := os.WriteFile(tmp, payload, 0o600); errWrite != nil {
		logger.Debug("保活 %s：写入凭证文件失败：%v", entry.Name, errWrite)
		return
	}
	if errRename := os.Rename(tmp, targetPath); errRename != nil {
		_ = os.Remove(tmp)
		logger.Debug("保活 %s：替换凭证文件失败：%v", entry.Name, errRename)
	}
}

// authWriteName 返回 uid 归一时的基准文件名。
//
// 宿主给同一条账号两个来源：Name 是注册键，Path 是物理文件；两者大小写
// 可能不同。注册键才是宿主用来判重的拼写，因此优先用它；Name 缺失时退回
// 即将写入的磁盘文件名（否则归一出来的拼写谁也不认）。
func authWriteName(entry core.HostAuth, targetPath string) string {
	if name := strings.TrimSpace(entry.Name); name != "" {
		return name
	}
	return filepath.Base(targetPath)
}

// refreshedStorageJSON 用供应商自己的合并逻辑更新凭证 JSON。
func refreshedStorageJSON(vendor core.Vendor, original []byte, updated *core.Credential) ([]byte, bool) {
	merger, okMerger := vendor.(core.StorageMerger)
	if !okMerger {
		return original, false
	}
	merged, errMerge := merger.MergeStorageJSON(original, updated)
	if errMerge != nil {
		return original, false
	}
	return merged, true
}
