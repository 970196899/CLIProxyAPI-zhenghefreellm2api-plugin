package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAccountEventsIsolation(t *testing.T) {
	const secret = "SENSITIVE-WB-DO-NOT-STORE"
	var r, other Renewals
	a := renewalCred(secret, secret+"-refresh")
	a.FileID = secret
	a.Label = secret
	b := renewalCred("b", "rb")
	b.FileID = "two"
	r.Bind(a)
	r.Bind(b)
	other.Bind(a)
	x := r.Events(a)
	if x == nil {
		t.Fatal("已绑定账号没有事件槽")
	}
	t1 := time.Unix(100, 0)
	t2 := t1.Add(time.Second)
	t3 := t2.Add(time.Second)
	first := SafeEvent{Stage: "renewal", Reason: "save_error", At: t1, Source: RenewalManual, Save: SaveOutcome{Hot: SaveFailed, Disk: SaveOK}}
	last := first
	last.At = t3
	last.Source = RenewalScheduled
	last.Save = SaveOutcome{Hot: SaveOK, Disk: SaveFailed}
	last.Rotated = true
	x.Record(last)
	x.Record(first)
	x.Record(SafeEvent{Stage: "chat", Reason: "rate_limited", At: t2, Model: r.SafeModel(secret), Code: secret, Source: RenewalSource(secret), Save: SaveOutcome{Hot: SaveState(secret)}})
	x.Record(SafeEvent{Stage: "chat", Reason: "rate_limited", At: t2, Model: r.SafeModel(secret + "2"), Code: "6004"})
	x.Record(SafeEvent{Stage: secret, Reason: secret, At: t3})
	x.Record(SafeEvent{Stage: "quota", Reason: "success", At: t3})
	d, ok := r.Diagnostics(a.FileID)
	if !ok || d.Region != "cn" || d.Account == "" || d.Health != "save_error" || len(d.Events) != 3 || !d.Success["quota"].Equal(t3) {
		t.Fatalf("归并错误：%+v", d)
	}
	e := d.Events[0]
	if e.Count != 2 || !e.At.Equal(t3) || e.Source != RenewalScheduled || e.Save.Disk != SaveFailed || !e.Rotated || d.LastRenewal == nil || !d.LastRenewal.At.Equal(t3) {
		t.Fatal("迟到事件覆盖了最新保存结果")
	}
	if d.Events[1].Model == d.Events[2].Model || r.SafeModel(secret) != r.SafeModel(secret) || r.SafeModel(secret) == other.SafeModel(secret) {
		t.Fatal("模型代号不稳定或跨实例复用")
	}
	raw, _ := json.Marshal(d)
	if strings.Contains(string(raw), secret) || strings.Contains(fmt.Sprintf("%+v", x), secret) {
		t.Fatal("内存或快照存在敏感值")
	}
	d.Events[0].Reason = "mutated"
	d.LastRenewal.Source = "mutated"
	delete(d.Success, "quota")
	again, _ := json.Marshal(x.Snapshot())
	if string(again) != string(raw) {
		t.Fatal("快照引用内部状态或同刻顺序不稳定")
	}
	for _, z := range []*AccountEvents{r.Events(b), other.Events(a)} {
		if q := z.Snapshot(); q.Account == d.Account || len(q.Events) != 0 || q.Health != "unverified" {
			t.Fatal("跨账号或实例污染")
		}
	}
	c := renewalCred("c", "rc")
	c.FileID = a.FileID
	r.Bind(c)
	x.Record(SafeEvent{Stage: "renewal", Reason: "revoked", At: t3})
	if fresh, ok := r.Diagnostics(a.FileID); !ok || fresh.Account == d.Account || fresh.Health != "unverified" || len(fresh.Events) != 0 || r.Events(a) != nil {
		t.Fatal("重绑收到旧证据")
	}
	r.Retire(c.FileID)
	if _, ok := r.Diagnostics(c.FileID); ok {
		t.Error("删除后仍可读取")
	}
}
