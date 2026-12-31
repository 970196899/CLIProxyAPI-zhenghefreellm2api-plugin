package core

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"sync"
	"time"
)

// ModelLabel 的原值不对外开放；只允许目录中的精确名称或本实例的匿名代号。
type ModelLabel struct{ label string }

func (m ModelLabel) MarshalJSON() ([]byte, error) { return json.Marshal(m.label) }
func (r *Renewals) SafeModel(id string) ModelLabel {
	if id == "" {
		return ModelLabel{}
	}
	if r.KnownModel != nil && r.KnownModel(id) {
		return ModelLabel{id}
	}
	r.initKey.Do(func() { rand.Read(r.modelKey[:]) })
	mac := hmac.New(sha256.New, r.modelKey[:])
	mac.Write([]byte(id))
	return ModelLabel{"model-" + hex.EncodeToString(mac.Sum(nil))}
}

type SafeEvent struct {
	Stage       string        `json:"stage"`
	Reason      string        `json:"reason"`
	At          time.Time     `json:"at"`
	Count       uint64        `json:"count"`
	Model       ModelLabel    `json:"model,omitzero"`
	Code        string        `json:"code,omitempty"`
	Source      RenewalSource `json:"source,omitempty"`
	Rotated     bool          `json:"rotated"`
	Save        SaveOutcome   `json:"save,omitzero"`
	RecoverAt   time.Time     `json:"recover_at,omitzero"`
	PluginUntil time.Time     `json:"plugin_until,omitzero"`
}
type AccountDiagnostics struct {
	Account         string               `json:"account"`
	Region          string               `json:"region"`
	Health          string               `json:"health"`
	LastRenewal     *SafeEvent           `json:"last_renewal,omitempty"`
	LastChat        string               `json:"last_chat,omitempty"`
	Success         map[string]time.Time `json:"success,omitempty"`
	Events          []SafeEvent          `json:"events"`
	HostUnavailable bool                 `json:"host_unavailable,omitempty"`
}
type eventKey struct {
	stage, reason string
	model         ModelLabel
}

// 每次绑定持有独立对象；撤销或重绑后在途调用只能写到已脱离的旧对象。
type AccountEvents struct {
	mu                                    sync.Mutex
	account, region                       string
	entries                               map[eventKey]SafeEvent
	success                               map[string]time.Time
	lastRenewal                           SafeEvent
	lastChat                              string
	health                                string
	healthAt, revoked, saveFailed, saveOK time.Time
}

func newAccountEvents(region string) *AccountEvents {
	if region != "cn" && region != "global" {
		return nil
	}
	return &AccountEvents{account: rand.Text(), region: region, entries: make(map[eventKey]SafeEvent), success: make(map[string]time.Time), health: "unverified"}
}
func (r *Renewals) Events(c *Credential) *AccountEvents {
	if c == nil || c.FileIDValue() == "" {
		return nil
	}
	value, ok := r.slots.Load(c.FileIDValue())
	if !ok {
		return nil
	}
	s := value.(*renewalSlot)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.belongs(c) {
		return nil
	}
	return s.events
}
func (r *Renewals) Diagnostics(id string) (AccountDiagnostics, bool) {
	value, ok := r.slots.Load(id)
	if !ok {
		return AccountDiagnostics{}, false
	}
	s := value.(*renewalSlot)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.events == nil {
		return AccountDiagnostics{}, false
	}
	return s.events.Snapshot(), true
}
func safeState(s SaveState) SaveState {
	switch s {
	case SaveOK, SaveFailed, SaveSkipped, SaveNA, SaveHandedOff:
		return s
	}
	return ""
}
func SafeEventCode(code string) string {
	switch code {
	case "", "12153", "11102", "6004", "14018", "11101", "11115", "11128", "11135", "11140":
		return code
	}
	if n, err := strconv.Atoi(code); err == nil && n >= 100 && n <= 599 && strconv.Itoa(n) == code {
		return code
	}
	return "unknown"
}
func (a *AccountEvents) Record(e SafeEvent) {
	if a == nil {
		return
	}
	switch e.Stage {
	case "authorization", "renewal", "quota", "chat":
	default:
		return
	}
	switch e.Reason {
	case "success", "length", "network", "rejected", "invalid_response", "revoked", "save_error", "rate_limited", "exhausted", "model_unavailable", "cooldown", "empty", "aborted", "interrupted", "business", "unavailable":
	default:
		return
	}
	switch e.Source {
	case RenewalHost, RenewalScheduled, RenewalManual, RenewalQuota, RenewalTask:
	default:
		e.Source = ""
	}
	e.Save = SaveOutcome{Hot: safeState(e.Save.Hot), Disk: safeState(e.Save.Disk)}
	e.Code = SafeEventCode(e.Code)
	if e.At.IsZero() {
		e.At = time.Now()
	}
	e.At = e.At.UTC()
	e.RecoverAt = e.RecoverAt.UTC()
	e.PluginUntil = e.PluginUntil.UTC()
	a.mu.Lock()
	defer a.mu.Unlock()
	success := e.Reason == "success" || e.Reason == "length"
	e.Count = 1
	if success {
		if !e.At.Before(a.success[e.Stage]) {
			a.success[e.Stage] = e.At
			if e.Stage == "chat" {
				a.lastChat = e.Reason
			}
		}
	} else {
		key := eventKey{e.Stage, e.Reason, e.Model}
		old := a.entries[key]
		e.Count = old.Count + 1
		if e.At.Before(old.At) {
			old.Count++
			a.entries[key] = old
		} else {
			a.entries[key] = e
		}
	}
	if e.Stage == "renewal" {
		if !e.At.Before(a.lastRenewal.At) {
			a.lastRenewal = e
		} else if a.lastRenewal.Reason == e.Reason {
			a.lastRenewal.Count = e.Count
		}
		if e.Reason == "save_error" && e.At.After(a.saveFailed) {
			a.saveFailed = e.At
		}
		if e.Save.Hot == SaveOK && e.Save.Disk == SaveOK && e.At.After(a.saveOK) {
			a.saveOK = e.At
		}
	}
	if e.Reason == "revoked" && e.At.After(a.revoked) {
		a.revoked = e.At
	}
	if e.At.Before(a.healthAt) {
		return
	}
	switch {
	case success && (e.Stage == "renewal" || e.Stage == "chat"):
		a.health = "healthy"
	case e.Reason == "network":
		a.health = "network"
	case e.Stage == "renewal" && !success:
		a.health = "renewal_error"
	default:
		return
	}
	a.healthAt = e.At
}
func (a *AccountEvents) Snapshot() AccountDiagnostics {
	a.mu.Lock()
	defer a.mu.Unlock()
	d := AccountDiagnostics{Account: a.account, Region: a.region, Health: a.health, LastChat: a.lastChat, Success: make(map[string]time.Time), Events: make([]SafeEvent, 0, len(a.entries))}
	if !a.revoked.IsZero() {
		d.Health = "reauthorize"
	} else if a.saveFailed.After(a.saveOK) {
		d.Health = "save_error"
	}
	if last := a.lastRenewal; !last.At.IsZero() {
		d.LastRenewal = &last
	}
	for k, v := range a.success {
		d.Success[k] = v
	}
	for _, v := range a.entries {
		d.Events = append(d.Events, v)
	}
	sort.Slice(d.Events, func(i, j int) bool {
		x, y := d.Events[i], d.Events[j]
		if !x.At.Equal(y.At) {
			return x.At.After(y.At)
		}
		if x.Stage != y.Stage {
			return x.Stage < y.Stage
		}
		if x.Reason != y.Reason {
			return x.Reason < y.Reason
		}
		return x.Model.label < y.Model.label
	})
	return d
}
