package core

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

type renewalStub struct {
	Vendor
	exchange func(context.Context, *Credential) (*Credential, bool, error)
}

func (v renewalStub) ID() string     { return "test" }
func (v renewalStub) Region() string { return "cn" }
func (v renewalStub) Refresh(ctx context.Context, c *Credential) (*Credential, bool, error) {
	return v.exchange(ctx, c)
}
func renewalCred(access, refresh string) *Credential {
	return &Credential{VendorID: "test", Region: "cn", UID: "u", FileID: "sample", Token: access, RefreshToken: refresh}
}
func renewalSaved(RenewalResult) (SaveOutcome, error) {
	return SaveOutcome{Hot: SaveOK, Disk: SaveOK}, nil
}

func TestRenewalFlight(t *testing.T) {
	for _, mode := range []string{"rotate", "unchanged", "exchangeError", "saveError", "leaderCancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithTimeout(context.Background(), time.Minute)
				defer stop()
				leader, cancel := context.WithCancel(ctx)
				defer cancel()
				var r Renewals
				var exchanges, commits int
				exchangeGate, saveGate := make(chan struct{}), make(chan struct{})
				failed := errors.New("exchange failed")
				v := renewalStub{exchange: func(c context.Context, before *Credential) (*Credential, bool, error) {
					exchanges++
					if exchanges > 2 {
						panic("多余换取")
					}
					select {
					case <-exchangeGate:
					case <-c.Done():
						return nil, false, c.Err()
					}
					if exchanges == 1 && mode == "exchangeError" {
						return nil, false, failed
					}
					if mode == "unchanged" {
						return renewalCred("a", "ra"), false, nil
					}
					return renewalCred("b", "rb"), true, nil
				}}
				save := func(res RenewalResult) (SaveOutcome, error) {
					commits++
					if commits > 2 {
						panic("多余提交")
					}
					if _, ok := r.Current(res.Credential); ok {
						t.Error("提交完成前泄露了新凭证")
					}
					select {
					case <-saveGate:
					case <-ctx.Done():
						return SaveOutcome{}, ctx.Err()
					}
					if mode == "saveError" {
						return SaveOutcome{Hot: SaveOK, Disk: SaveFailed}, ErrRenewalSave
					}
					return renewalSaved(res)
				}
				type reply struct {
					res RenewalResult
					err error
				}
				out := make(chan reply, 6)
				launch := func(c context.Context, source RenewalSource, before *Credential) {
					go func() { res, err := r.Do(c, v, before, source, save); out <- reply{res, err} }()
				}
				launch(leader, RenewalHost, renewalCred("a", "ra"))
				synctest.Wait()
				for _, source := range []RenewalSource{RenewalScheduled, RenewalManual, RenewalQuota} {
					launch(ctx, source, renewalCred("a", "ra"))
				}
				waiter, drop := context.WithCancel(ctx)
				launch(waiter, RenewalManual, renewalCred("a", "ra"))
				synctest.Wait()
				drop()
				synctest.Wait()
				if len(out) != 1 || !errors.Is((<-out).err, context.Canceled) || exchanges != 1 {
					t.Fatal("等待者取消未独立退出或重复交换")
				}
				if mode == "leaderCancel" {
					cancel()
					synctest.Wait()
				}
				close(exchangeGate)
				synctest.Wait()
				want := 4
				if mode != "exchangeError" && mode != "leaderCancel" {
					if mode != "unchanged" {
						launch(ctx, RenewalManual, renewalCred("b", "rb"))
						want++
					}
					launch(ctx, RenewalManual, renewalCred("a", "ra"))
					want++
					synctest.Wait()
					if len(out) != 0 || commits != 1 || exchanges != 1 {
						t.Fatal("保存未完成即返回或发起了下一轮")
					}
				}
				close(saveGate)
				synctest.Wait()
				if len(out) != want {
					t.Fatalf("被唤醒数=%d, want %d", len(out), want)
				}
				var first RenewalResult
				for i := 0; i < want; i++ {
					got := <-out
					if mode == "exchangeError" || mode == "leaderCancel" {
						target := failed
						if mode == "leaderCancel" {
							target = context.Canceled
						}
						if !errors.Is(got.err, target) || got.res.Credential != nil || commits != 0 {
							t.Fatalf("未共享失败: %v", got.err)
						}
						continue
					}
					if mode == "saveError" {
						if !errors.Is(got.err, ErrRenewalSave) || got.res.Save.Disk != SaveFailed {
							t.Fatal("保存错误丢失")
						}
					} else if got.err != nil || got.res.Save.Hot != SaveOK {
						t.Fatalf("保存结果: %v", got.err)
					}
					if got.res.Source != RenewalHost || got.res.Credential == nil || got.res.Rotated != (mode != "unchanged") {
						t.Fatal("来源、凭证或轮换标记不一致")
					}
					if i == 0 {
						first = got.res
					} else if got.res.Credential != first.Credential || got.res.Ticket != first.Ticket {
						t.Fatal("未共享同一结果")
					}
				}
				if mode == "unchanged" || mode == "exchangeError" || mode == "leaderCancel" {
					if _, err := r.Do(ctx, v, renewalCred("a", "ra"), RenewalManual, save); err != nil || exchanges != 2 {
						t.Fatalf("不能独立重入: %d %v", exchanges, err)
					}
				} else {
					late, err := r.Do(ctx, v, renewalCred("a", "ra"), RenewalQuota, save)
					if !late.Reused || late.Credential != first.Credential || exchanges != 1 || commits != 1 || (err != nil) != (mode == "saveError") {
						t.Fatalf("复用了已退役凭证或丢失保存结果: %v", err)
					}
				}
			})
		})
	}
}

func TestRenewalGeneration(t *testing.T) {
	var r Renewals
	calls := 0
	v := renewalStub{exchange: func(_ context.Context, before *Credential) (*Credential, bool, error) {
		calls++
		switch calls {
		case 1:
			return renewalCred("a", "rb"), true, nil
		case 2:
			return renewalCred("c", "rc"), true, nil
		case 3:
			return renewalCred("d", "rc"), true, nil
		case 4:
			if before.Token != "d" {
				t.Fatal("复用了过时 access")
			}
			return renewalCred("d", "rc"), false, nil
		default:
			t.Fatal("意外换取")
			return nil, false, nil
		}
	}}
	do := func(c *Credential) RenewalResult {
		t.Helper()
		out, err := r.Do(t.Context(), v, c, RenewalManual, renewalSaved)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	a := renewalCred("a", "ra")
	b := do(a)
	c := do(b.Credential)
	if !b.Rotated || c.Ticket.Binding != b.Ticket.Binding || c.Ticket.Revision <= b.Ticket.Revision {
		t.Fatal("同访问令牌的轮换未推进修订")
	}
	for _, late := range []*Credential{a, b.Credential} {
		if got := do(late); !got.Reused || got.Ticket != c.Ticket || got.Credential.Token != "c" {
			t.Fatal("未返回最新同链凭证")
		}
	}
	d := do(c.Credential)
	if d.Rotated || d.Ticket.Revision <= c.Ticket.Revision || do(c.Credential).Reused || calls != 4 {
		t.Fatal("同 refresh 不应当成轮换或历史成功")
	}
	if _, err := json.Marshal(d); err == nil {
		t.Fatal("内部结果不得序列化")
	}
	for _, wrong := range []*Credential{renewalCred("x", "unknown"), renewalCred("x", ""), {FileID: "sample", Region: "global", VendorID: "test", RefreshToken: "rc"}, {FileID: "sample", Region: "cn", VendorID: "test", UID: "other", RefreshToken: "rc"}} {
		if _, err := r.Do(t.Context(), v, wrong, RenewalHost, renewalSaved); err == nil {
			t.Error("误接纳冲突的身份或凭证")
		}
	}
	other := renewalCred("a", "ra")
	other.FileID = "other"
	if id := r.Bind(other); id == 0 || id == d.Ticket.Binding {
		t.Fatal("不同账号共用授权")
	}
	rebound := renewalCred("a", "new")
	if id := r.Bind(rebound); id == 0 || id == d.Ticket.Binding || id != r.Bind(rebound) {
		t.Fatal("授权代次未更新或不幂等")
	}
	for _, old := range []*Credential{a, b.Credential, c.Credential, d.Credential} {
		if _, ok := r.Current(old); ok {
			t.Error("重绑后仍可取新授权")
		}
		if _, err := r.Do(t.Context(), v, old, RenewalHost, renewalSaved); err == nil {
			t.Error("重绑后仍接纳旧请求")
		}
	}
	r.Retire("sample")
	if _, err := r.Do(t.Context(), v, rebound, RenewalHost, renewalSaved); err == nil {
		t.Fatal("删除后复活")
	}
	if _, ok := r.Current(other); !ok {
		t.Fatal("删除波及其他账号")
	}
}

func TestRenewalDeliveryFence(t *testing.T) {
	for _, mode := range []string{"commitFirst", "deliverFirst", "rebind"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithTimeout(context.Background(), time.Minute)
				defer stop()
				var r Renewals
				calls := 0
				proceed := make(chan struct{})
				v := renewalStub{exchange: func(_ context.Context, c *Credential) (*Credential, bool, error) {
					calls++
					switch calls {
					case 1:
						return renewalCred("b", "rb"), true, nil
					case 2:
						if mode == "rebind" {
							select {
							case <-proceed:
							case <-ctx.Done():
								return nil, false, ctx.Err()
							}
						}
						return renewalCred("c", "rc"), true, nil
					default:
						panic("多余换取")
					}
				}}
				a := renewalCred("a", "ra")
				b, err := r.Do(ctx, v, a, RenewalHost, renewalSaved)
				if err != nil {
					t.Fatal(err)
				}
				stale, err := r.Do(ctx, v, a, RenewalQuota, renewalSaved)
				if err != nil || stale.Ticket != b.Ticket {
					t.Fatal("未取得 B 票据")
				}
				committed, delivered := false, ""
				block := func() error {
					select {
					case <-proceed:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				writes := make(chan error, 1)
				reads := make(chan error, 1)
				write := func() {
					_, e := r.Do(ctx, v, b.Credential, RenewalManual, func(result RenewalResult) (SaveOutcome, error) {
						if mode == "commitFirst" {
							if e := block(); e != nil {
								return SaveOutcome{}, e
							}
						}
						committed = true
						return renewalSaved(result)
					})
					writes <- e
				}
				read := func() {
					reads <- r.Deliver(ctx, "sample", stale.Ticket, func(current RenewalResult) error {
						if mode == "deliverFirst" {
							if e := block(); e != nil {
								return e
							}
						}
						delivered = current.Credential.Token
						return nil
					})
				}
				if mode == "deliverFirst" {
					go read()
					synctest.Wait()
					go write()
				} else {
					go write()
					synctest.Wait()
					if mode == "rebind" {
						if err := r.WithWrite(ctx, "sample", func() error { r.Bind(renewalCred("z", "rz")); return nil }); err != nil {
							t.Fatal(err)
						}
					}
					go read()
				}
				synctest.Wait()
				if committed || delivered != "" {
					t.Fatal("交付与提交相互穿透")
				}
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				if err := r.Deliver(canceled, "sample", b.Ticket, func(RenewalResult) error { t.Fatal("取消后仍交付"); return nil }); !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				close(proceed)
				synctest.Wait()
				if len(writes) != 1 || len(reads) != 1 || calls != 2 {
					t.Fatal("屏障没有释放或交换次数有误")
				}
				werr, rerr := <-writes, <-reads
				if mode == "rebind" {
					if werr == nil || rerr == nil || committed || delivered != "" {
						t.Fatal("重绑后仍然提交或交付")
					}
					return
				}
				want := "c"
				if mode == "deliverFirst" {
					want = "b"
				}
				if werr != nil || rerr != nil || !committed || delivered != want {
					t.Fatalf("交付=%q want=%q 写=%v 读=%v", delivered, want, werr, rerr)
				}
			})
		})
	}
}
