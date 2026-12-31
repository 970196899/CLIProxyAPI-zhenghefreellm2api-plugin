package tasks

// 本文件是「凭证续期 + 写回」的唯一编排。
//
// 此前这件事有两份实现：管理端点的批量保活，以及 workbuddy 在
// RunScheduled(keepalive) 里自己发宿主 RPC + 写磁盘。后者让供应商包依赖了
// internal/hostbridge，破坏了「vendor 只依赖 core/hostbridge/logger」的边界，
// 而且两份实现的「合并 → host.auth.save → 落盘」逻辑会各自漂移。
//
// 现在供应商只负责一件事：实现 core.Refresher 刷新 token；写回由本文件统一
// 完成，供应商因此不必认识宿主。

import (
	"context"
	"errors"
	"sync"

	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/auth"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/logger"
)

// KeepaliveResult 是一个账号的续期结果（管理端点 JSON 契约的一部分）。
type KeepaliveResult struct {
	AuthID   string            `json:"auth_id"`
	Label    string            `json:"label"`
	VendorID string            `json:"vendor_id,omitempty"`
	Realm    string            `json:"realm"`
	OK       bool              `json:"ok"`
	Message  string            `json:"message"`
	Status   string            `json:"status,omitempty"`
	Save     *core.SaveOutcome `json:"save,omitempty"`
}

func (a *accountContext) snapshot() auth.Account {
	return auth.Account{Entry: a.entry, Vendor: a.vendor, Credential: a.credential, RawJSON: a.rawJSON, FilePath: a.filePath}
}

// renew 只有首发执行保存。入队用本次请求的凭证，而不是事后重读的凭证。
func (s *Service) renew(ctx context.Context, callbackID string, r *core.Renewals, item auth.Account, before *core.Credential, source core.RenewalSource) (core.RenewalResult, error) {
	saver, _ := s.deps.(RenewalSaver)
	if prep, ok := s.deps.(interface {
		PrepareRenewal(auth.Account) RenewalSaver
	}); ok && ctx.Err() == nil {
		saver = prep.PrepareRenewal(item)
	}
	return r.Do(ctx, item.Vendor, before, source, func(next core.RenewalResult) (core.SaveOutcome, error) {
		if !next.Changed {
			return core.SaveOutcome{Hot: core.SaveNA, Disk: core.SaveNA}, nil
		}
		out := core.SaveOutcome{Hot: core.SaveSkipped, Disk: core.SaveSkipped}
		if saver != nil {
			out = saver.SaveRenewal(ctx, callbackID, item, next.Credential)
		}
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if out.Hot != core.SaveOK || out.Disk != core.SaveOK {
			return out, core.ErrRenewalSave
		}
		return out, nil
	})
}

// RefreshForQuota 以实际收到 401 的快照入队。重新枚举的原件只用于核验和保存。
func (s *Service) RefreshForQuota(ctx context.Context, callbackID string, item auth.Account, failed *core.Credential) (core.RenewalResult, error) {
	if err := ctx.Err(); err != nil {
		return core.RenewalResult{}, err
	}
	provider, ok := core.As[core.RenewalProvider](item.Vendor)
	if !ok || failed.FileIDValue() == "" || failed.FileIDValue() != item.Credential.FileIDValue() || failed.VendorIDValue() != item.Vendor.ID() {
		return core.RenewalResult{}, core.ErrRenewalStale
	}
	r := provider.Renewals()
	if current, ready := r.Current(failed); ready {
		observed, valid := r.Current(item.Credential)
		if !valid || observed.Ticket.Binding != current.Ticket.Binding {
			return core.RenewalResult{}, core.ErrRenewalStale
		}
		if !auth.SameSnapshot(current.Credential, failed) {
			current.Reused = true
			if current.Save.Hot == core.SaveFailed || current.Save.Disk == core.SaveFailed || current.Save.Hot == core.SaveSkipped {
				return current, core.ErrRenewalSave
			}
			return current, nil
		}
	}
	return s.renew(ctx, callbackID, r, item, failed, core.RenewalQuota)
}

// UseQuotaRenewal 在实际重查时重新核验，不能用闭包返回时捕获的旧快照出站。
func (s *Service) UseQuotaRenewal(ctx context.Context, v core.Vendor, res core.RenewalResult, failed *core.Credential, query func(*core.Credential) error) error {
	provider, ok := core.As[core.RenewalProvider](v)
	if !ok || res.Credential.FileIDValue() != failed.FileIDValue() || res.Credential.VendorIDValue() != v.ID() {
		return core.ErrRenewalStale
	}
	r := provider.Renewals()
	return r.Deliver(ctx, failed.FileIDValue(), res.Ticket, func(current core.RenewalResult) error {
		if _, valid := r.Current(failed); !valid || current.Credential.TokenValue() == "" || current.Credential.TokenValue() == failed.TokenValue() {
			return core.ErrRenewalStale
		}
		return query(current.Credential)
	})
}

// QuotaAttempt 仅随本次调用返回；同 access 的续期票据只用于确定失效，不是成功回填许可。
type QuotaAttempt struct {
	Request, SameAccess core.RenewalTicket
}

// QueryRenewingQuota 共用两处入口的重试编排。首查不持闸跨网络；只有重查在交付区内完成。
func (s *Service) QueryRenewingQuota(ctx context.Context, v core.Vendor, c *core.Credential, load func() (auth.Account, error), query func(*core.Credential) (*pluginapi.QuotaFetchResponse, error)) (*pluginapi.QuotaFetchResponse, QuotaAttempt, error) {
	var attempt QuotaAttempt
	provider, ok := core.As[core.RenewalProvider](v)
	if !ok || c.FileIDValue() == "" {
		response, err := core.QueryWithRetry(ctx, query, c, nil)
		return response, attempt, err
	}
	r := provider.Renewals()
	var failed *core.Credential
	var renewal core.RenewalResult
	var firstErr error
	action := func(_ *core.Credential) (response *pluginapi.QuotaFetchResponse, err error) {
		if renewal.Credential == nil {
			err = r.WithWrite(ctx, c.FileIDValue(), func() error {
				current, valid := r.Current(c)
				if !valid {
					return core.ErrRenewalStale
				}
				failed, attempt.Request = current.Credential, current.Ticket
				return nil
			})
			if err != nil {
				return nil, err
			}
			response, firstErr = query(failed)
			return response, firstErr
		}
		delivered := false
		err = s.UseQuotaRenewal(ctx, v, renewal, failed, func(latest *core.Credential) error {
			current, valid := r.Current(latest)
			if !valid {
				return core.ErrRenewalStale
			}
			attempt.Request = current.Ticket
			delivered = true
			var queryErr error
			response, queryErr = query(latest)
			return queryErr
		})
		if !delivered {
			return nil, firstErr
		}
		return response, err
	}
	response, err := core.QueryWithRetry(ctx, action, c, func() *core.Credential {
		if ctx.Err() != nil {
			return nil
		}
		item, err := load()
		if err != nil || item.Vendor != v {
			return nil
		}
		res, err := s.RefreshForQuota(ctx, "", item, failed)
		if err != nil && !errors.Is(err, core.ErrRenewalSave) || ctx.Err() != nil || res.Ticket.Binding != attempt.Request.Binding || res.Credential.TokenValue() == "" {
			return nil
		}
		if res.Credential.TokenValue() == failed.TokenValue() {
			attempt.SameAccess = res.Ticket
			return nil
		}
		renewal = res
		return res.Credential
	})
	return response, attempt, err
}

// RefreshAccount 的布尔值供既有任务决定是否重试，不代表已写盘。
func (s *Service) RefreshAccount(ctx context.Context, callbackID string, account *accountContext) (refreshed bool, err error) {
	if provider, ok := core.As[core.RenewalProvider](account.vendor); ok {
		r := provider.Renewals()
		res, err := s.renew(ctx, callbackID, r, account.snapshot(), account.credential, core.RenewalTask)
		if err != nil && !errors.Is(err, core.ErrRenewalSave) {
			return false, err
		}
		err = r.Deliver(ctx, account.uid(), res.Ticket, func(current core.RenewalResult) error {
			if current.Credential.TokenValue() == "" {
				return core.ErrRenewalStale
			}
			account.credential = current.Credential
			return nil
		})
		return err == nil, err
	}
	// 未参与跨入口协调的供应商保留原有串行与去重语义。
	authID := core.FirstNonEmpty(account.entry.ID, account.entry.Name, account.uid())
	before := account.credential.TokenValue()
	reuse, unlock := s.refreshGate.begin(authID, before)
	defer unlock()
	if reuse {
		// 这份凭证已被并发的续期刷新并写回；再刷一次只会拿旧 refresh_token
		// 换回 invalid_grant，把一个正常账号变成「需要重新授权」。
		return true, nil
	}
	updated, changed, errRefresh := core.RefreshVendor(account.vendor, ctx, account.credential)
	if errRefresh != nil {
		return false, errRefresh
	}
	if !changed {
		return false, nil
	}
	s.refreshGate.finish(authID, before, updated.TokenValue())
	s.deps.SaveRefreshedCredential(ctx, callbackID, account.vendor,
		account.entry, account.rawJSON, updated, account.filePath)
	return true, nil
}

// refreshGate 按账号串行化续期，并复用「同一份凭证已经刷过」的结果。
//
// 只靠加锁不够：后到的调用手里仍是续期前的快照，解锁后再刷一次等于用旧
// refresh_token 打上游。因此再记一份「本次刷新的前后 access token」指纹，
// 输入 token 与上次刷新的输入相同时直接复用那次结果。
//
// 条目数只与账号数同阶（每账号一条），不随调用次数增长。
type refreshGate struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
	done  map[string]refreshDone
}

// refreshDone 是一次成功刷新的凭证指纹。
type refreshDone struct {
	before string // 刷新前的 access token
	after  string // 刷新后的 access token
}

// begin 取得该账号的续期权；reuse 为 true 表示手里的凭证已被并发的续期
// 刷过，调用方应直接复用那次结果，不要再打上游。
func (g *refreshGate) begin(authID, accessToken string) (reuse bool, unlock func()) {
	lock := g.lockFor(authID)
	lock.Lock()

	g.mu.Lock()
	record, okRecord := g.done[authID]
	g.mu.Unlock()
	// before == after 说明上游并没换 token，指纹不可用于判重。
	reuse = okRecord && accessToken != "" && record.before != record.after && accessToken == record.before
	return reuse, lock.Unlock
}

// finish 记录一次成功刷新的指纹。
func (g *refreshGate) finish(authID, before, after string) {
	g.mu.Lock()
	if g.done == nil {
		g.done = map[string]refreshDone{}
	}
	g.done[authID] = refreshDone{before: before, after: after}
	g.mu.Unlock()
}

// lockFor 取（必要时创建）某账号的续期锁。
func (g *refreshGate) lockFor(authID string) *sync.Mutex {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.locks == nil {
		g.locks = map[string]*sync.Mutex{}
	}
	lock, okLock := g.locks[authID]
	if !okLock {
		lock = &sync.Mutex{}
		g.locks[authID] = lock
	}
	return lock
}

// Keepalive 对全部（或指定的）账号执行 token 续期，供管理端点调用。
//
// 逐账号的失败不影响其它账号：结果里逐条给出原因，由调用方汇总。
func (s *Service) Keepalive(ctx context.Context, callbackID string, targets []string, concurrency int) []KeepaliveResult {
	loaded, _ := s.deps.Pool().Load(ctx, callbackID, auth.Options{
		Targets:       targets,
		EnabledRealms: s.deps.Config().EnabledRealms,
	})
	jobs := make([]*accountContext, 0, len(loaded))
	for _, item := range loaded {
		jobs = append(jobs, newAccountContext(item))
	}
	return auth.RunBatch(jobs, concurrency, func(job *accountContext) KeepaliveResult {
		return s.keepaliveOne(ctx, callbackID, job)
	})
}

// keepaliveOne 是单账号的续期与结果归一。
func (s *Service) keepaliveOne(ctx context.Context, callbackID string, account *accountContext) KeepaliveResult {
	return s.keepaliveFrom(ctx, callbackID, account, core.RenewalManual)
}

func (s *Service) keepaliveFrom(ctx context.Context, callbackID string, account *accountContext, source core.RenewalSource) KeepaliveResult {
	label := account.label()
	result := KeepaliveResult{
		AuthID:   core.FirstNonEmpty(account.entry.ID, account.entry.Name),
		Label:    label,
		VendorID: account.vendor.ID(),
		Realm:    account.credential.RegionValue(),
	}
	if provider, ok := core.As[core.RenewalProvider](account.vendor); ok {
		res, err := s.renew(ctx, callbackID, provider.Renewals(), account.snapshot(), account.credential, source)
		if res.Credential != nil {
			result.Save = &res.Save
		}
		switch {
		case errors.Is(err, core.ErrRenewalSave):
			result.Status, result.Message = "save_error", "续期后保存异常"
		case err != nil || res.Credential.TokenValue() == "":
			result.Status, result.Message = "failure", "凭证续期失败"
		case res.Source == core.RenewalHost && res.Save.Hot == core.SaveHandedOff:
			result.OK, result.Status, result.Message = true, "handed_off", "已交宿主"
		case !res.Changed:
			result.OK, result.Status, result.Message = true, "unchanged", "凭证有效（未变更）"
		case res.Save.Hot == core.SaveOK && res.Save.Disk == core.SaveOK:
			result.OK, result.Status, result.Message = true, "saved", "续期已保存"
		default:
			result.Status, result.Message = "save_error", "续期后保存异常"
		}
		return result
	}
	refreshed, errRefresh := s.RefreshAccount(ctx, callbackID, account)
	if errRefresh != nil {
		result.Message = errRefresh.Error()
		logger.Error("保活 %s：%v", label, errRefresh)
		return result
	}
	result.OK = true
	if refreshed {
		result.Message = "Token 续期成功"
	} else {
		result.Message = "凭证有效（未变更）"
	}
	logger.Info("保活 %s：已刷新=%t", label, refreshed)
	return result
}
