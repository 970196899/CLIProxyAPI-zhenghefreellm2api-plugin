package core

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"sync/atomic"
)

// RenewalProvider 仅由需要跨入口协调续期的区域实例实现。零值即可使用。
type RenewalProvider interface{ Renewals() *Renewals }

type RenewalSource string

const (
	RenewalHost      RenewalSource = "host"
	RenewalScheduled RenewalSource = "scheduled"
	RenewalManual    RenewalSource = "manual"
	RenewalQuota     RenewalSource = "quota"
	RenewalTask      RenewalSource = "task"
)

type SaveState string

const (
	SaveOK        SaveState = "saved"
	SaveFailed    SaveState = "failed"
	SaveSkipped   SaveState = "skipped"
	SaveNA        SaveState = "not_applicable"
	SaveHandedOff SaveState = "handed_off"
)

type SaveOutcome struct {
	Hot  SaveState `json:"hot"`
	Disk SaveState `json:"disk"`
}
type RenewalTicket struct{ Binding, Revision uint64 }

// RenewalResult 仅在插件内部流转。Credential 指向只读快照，不得就地改写。
type RenewalResult struct {
	Credential               *Credential
	Ticket                   RenewalTicket
	Source                   RenewalSource
	Changed, Rotated, Reused bool
	Save                     SaveOutcome
}

func (RenewalResult) MarshalJSON() ([]byte, error) { return nil, errors.New("internal renewal result") }

var (
	ErrRenewalSave  = errors.New("凭证保存异常")
	ErrRenewalStale = errors.New("凭证已失效或授权已变更")
)

type Renewals struct {
	KnownModel func(string) bool
	initKey    sync.Once
	modelKey   [32]byte
	slots      sync.Map // 供应商和区域由实例隔离，键是规范 FileID。
	sequence   atomic.Uint64
}

type renewalSlot struct {
	events  *AccountEvents
	mu      sync.Mutex
	writing chan struct{} // 非空时仅占用本账号的提交权，不持 mu 调用宿主。
	ready   RenewalResult
	retired map[[32]byte]uint64
	flight  *renewalFlight
	// 换取已经成功但首发在等提交权时取消，当前写者退出时仍须封存新值。
	unsaved *RenewalResult
}

type renewalFlight struct {
	done    chan struct{}
	result  RenewalResult
	err     error
	pending *Credential
}

func (r *Renewals) slot(id string) *renewalSlot {
	if value, ok := r.slots.Load(id); ok {
		return value.(*renewalSlot)
	}
	value, _ := r.slots.LoadOrStore(id, &renewalSlot{retired: make(map[[32]byte]uint64)})
	return value.(*renewalSlot)
}

func renewalKey(c *Credential) [32]byte {
	if refresh := c.RefreshTokenValue(); refresh != "" {
		return sha256.Sum256([]byte("r:" + refresh))
	}
	return sha256.Sum256([]byte("a:" + c.TokenValue()))
}
func sameOwner(a, b *Credential) bool {
	if a == nil || b == nil || a.FileIDValue() != b.FileIDValue() || a.VendorIDValue() != b.VendorIDValue() || a.RegionValue() != b.RegionValue() {
		return false
	}
	x, y := a.UIDValue(), b.UIDValue()
	return x == "" || y == "" || x == y
}

// 持 mu 操作。退役摘要只标明授权归属，绝不保留旧令牌供重试。
func (s *renewalSlot) belongs(c *Credential) bool {
	current := s.ready.Credential
	if !sameOwner(current, c) {
		return false
	}
	key := renewalKey(c)
	return key == renewalKey(current) || s.retired[key] == s.ready.Ticket.Binding || (s.flight != nil && s.flight.pending != nil && key == renewalKey(s.flight.pending))
}
func (s *renewalSlot) replace(c *Credential, binding uint64) {
	if old := s.ready.Credential; old != nil {
		s.retired[renewalKey(old)] = s.ready.Ticket.Binding
	}
	if f := s.flight; f != nil {
		if f.pending != nil {
			s.retired[renewalKey(f.pending)] = s.ready.Ticket.Binding
		}
		f.err = ErrRenewalStale
		close(f.done)
		s.flight = nil
	}
	s.unsaved = nil
	s.events = nil
	if c != nil {
		s.events = newAccountEvents(c.RegionValue())
	}
	s.ready = RenewalResult{Credential: c, Ticket: RenewalTicket{Binding: binding, Revision: 1}}
}

// Bind 只用于已确认的授权；重绑和删除须在 WithWrite 内完成。
func (r *Renewals) Bind(c *Credential) uint64 {
	if c == nil || c.FileIDValue() == "" {
		return 0
	}
	s := r.slot(c.FileIDValue())
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.belongs(c) {
		return s.ready.Ticket.Binding
	}
	if _, retired := s.retired[renewalKey(c)]; retired {
		return 0
	}
	s.replace(c, r.sequence.Add(1))
	return s.ready.Ticket.Binding
}
func (r *Renewals) Retire(id string) {
	if id == "" {
		return
	}
	s := r.slot(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replace(nil, r.sequence.Add(1))
}

// Current 只读同链已定稿的凭证；不能用它代替最终交付时的校验。
func (r *Renewals) Current(c *Credential) (RenewalResult, bool) {
	if c == nil || c.FileIDValue() == "" {
		return RenewalResult{}, false
	}
	s := r.slot(c.FileIDValue())
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.belongs(c) || s.unsaved != nil || s.flight != nil && s.flight.pending != nil {
		return RenewalResult{}, false
	}
	return s.ready, true
}

func (s *renewalSlot) enter(ctx context.Context) error {
	for {
		s.mu.Lock()
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			return err
		}
		wait := s.writing
		if wait == nil {
			s.writing = make(chan struct{})
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
func (s *renewalSlot) leave() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unsaved != nil {
		s.ready = *s.unsaved
		s.unsaved = nil
	}
	close(s.writing)
	s.writing = nil
}
func (r *Renewals) WithWrite(ctx context.Context, id string, fn func() error) error {
	if id == "" {
		return ErrRenewalStale
	}
	s := r.slot(id)
	if err := s.enter(ctx); err != nil {
		return err
	}
	defer s.leave()
	return fn()
}

// Deliver 在同一个提交区内重取最新结果并实际交付，不让下一次轮换插队。
func (r *Renewals) Deliver(ctx context.Context, id string, ticket RenewalTicket, use func(RenewalResult) error) error {
	return r.WithWrite(ctx, id, func() error {
		s := r.slot(id)
		s.mu.Lock()
		current := s.ready
		s.mu.Unlock()
		if current.Credential == nil || current.Ticket.Binding != ticket.Binding || ticket.Revision == 0 || current.Ticket.Revision < ticket.Revision {
			return ErrRenewalStale
		}
		return use(current)
	})
}

// Do 只在同一轮共享成功或错误。refresh 未轮换时后续独立请求仍需正常续期。
func (r *Renewals) Do(ctx context.Context, v Vendor, before *Credential, source RenewalSource, commit func(RenewalResult) (SaveOutcome, error)) (RenewalResult, error) {
	if err := ctx.Err(); err != nil {
		return RenewalResult{}, err
	}
	if before == nil || before.FileIDValue() == "" || before.RefreshTokenValue() == "" || before.VendorIDValue() != v.ID() || before.RegionValue() != v.Region() {
		return RenewalResult{}, ErrRenewalStale
	}
	id := before.FileIDValue()
	s := r.slot(id)
	s.mu.Lock()
	if s.ready.Ticket.Binding == 0 {
		s.replace(before, r.sequence.Add(1))
	}
	if !s.belongs(before) || s.unsaved != nil {
		s.mu.Unlock()
		return RenewalResult{}, ErrRenewalStale
	}
	current := s.ready
	if f := s.flight; f != nil {
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return RenewalResult{}, ctx.Err()
		case <-f.done:
		}
		if err := ctx.Err(); err != nil {
			return RenewalResult{}, err
		}
		s.mu.Lock()
		valid := current.Ticket.Binding == s.ready.Ticket.Binding
		s.mu.Unlock()
		if !valid {
			return RenewalResult{}, ErrRenewalStale
		}
		res := f.result
		res.Reused = true
		return res, f.err
	}
	if renewalKey(before) != renewalKey(current.Credential) {
		s.mu.Unlock()
		current.Reused = true
		if current.Save.Hot == SaveFailed || current.Save.Disk == SaveFailed || current.Save.Hot == SaveSkipped {
			return current, ErrRenewalSave
		}
		return current, nil
	}
	f := &renewalFlight{done: make(chan struct{})}
	s.flight = f
	s.mu.Unlock()
	return s.exchange(ctx, f, current, v, source, commit)
}

func (s *renewalSlot) exchange(ctx context.Context, f *renewalFlight, current RenewalResult, v Vendor, source RenewalSource, commit func(RenewalResult) (SaveOutcome, error)) (res RenewalResult, err error) {
	acquired := false
	defer func() {
		s.mu.Lock()
		if s.flight != f {
			res, err = RenewalResult{}, ErrRenewalStale
		} else {
			if res.Credential != nil {
				if res.Rotated {
					s.retired[renewalKey(current.Credential)] = current.Ticket.Binding
				}
				if !acquired && s.writing != nil {
					copy := res
					s.unsaved = &copy
				} else {
					s.ready = res
				}
			}
			// 仅首发交换进入此处，必须先定稿两处保存结果再唤醒等待者。
			if provider, ok := v.(interface{ RenewalEvent(error) SafeEvent }); ok {
				event := provider.RenewalEvent(err)
				event.Stage, event.Source, event.Save, event.Rotated = "renewal", source, res.Save, res.Rotated
				if res.Credential != nil && res.Changed && !(res.Save.Hot == SaveHandedOff || res.Save.Hot == SaveOK && res.Save.Disk == SaveOK) {
					event.Reason = "save_error"
				}
				s.events.Record(event)
			}
			f.result, f.err = res, err
			s.flight = nil
			close(f.done)
		}
		s.mu.Unlock()
		if acquired {
			s.leave()
		}
	}()
	next, changed, err := RefreshVendor(v, ctx, current.Credential)
	if err != nil {
		return RenewalResult{}, err
	}
	if !sameOwner(current.Credential, next) || next.TokenValue() == "" || next.RefreshTokenValue() == "" {
		return RenewalResult{}, ErrRenewalStale
	}
	res = RenewalResult{Credential: next, Ticket: current.Ticket, Source: source, Changed: changed, Rotated: renewalKey(current.Credential) != renewalKey(next), Save: SaveOutcome{Hot: SaveSkipped, Disk: SaveSkipped}}
	if changed {
		res.Ticket.Revision++
	}
	if err = s.enter(ctx); err != nil {
		return res, err
	}
	acquired = true
	s.mu.Lock()
	if s.flight != f || s.ready.Ticket != current.Ticket {
		s.mu.Unlock()
		return RenewalResult{}, ErrRenewalStale
	}
	f.pending = next
	s.mu.Unlock()
	if err = ctx.Err(); err != nil {
		return res, err
	}
	res.Save, err = commit(res)
	if err == nil {
		err = ctx.Err()
	}
	return res, err
}
