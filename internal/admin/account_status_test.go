package admin

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDisplayedAccountStatusClearsStaleErrorAfterSuccessfulQuota(t *testing.T) {
	if got := displayedAccountStatus("error", true); got != "active" {
		t.Fatalf("status = %q, want active", got)
	}
}

func TestDisplayedAccountStatusPreservesErrorWhenQuotaFails(t *testing.T) {
	if got := displayedAccountStatus("error", false); got != "error" {
		t.Fatalf("status = %q, want error", got)
	}
}

func TestDisplayedAccountStatusPreservesOtherStatuses(t *testing.T) {
	for _, status := range []string{"active", "disabled", "unavailable", ""} {
		if got := displayedAccountStatus(status, true); got != status {
			t.Fatalf("status %q became %q", status, got)
		}
	}
}

func TestWBPanelStatus(t *testing.T) {
	var row accountSummary
	if err := json.Unmarshal([]byte(`{"disabled":true,"status":"error","diagnostics":{"health":"reauthorize","host_unavailable":true,"raw":"PRIVATE-WB"},"quota":{"ok":true}}`), &row); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(row)
	if !strings.Contains(string(b), `"health":"reauthorize"`) || !strings.Contains(string(b), `"host_unavailable":true`) || strings.Contains(string(b), "PRIVATE-WB") || !row.Disabled || row.Status != "error" {
		t.Fatal("凭证健康、宿主状态及启停没有独立保留")
	}
	legacy, _ := json.Marshal(accountSummary{})
	if strings.Contains(string(legacy), "diagnostics") {
		t.Error("未参与供应商新增了诊断字段")
	}
}
