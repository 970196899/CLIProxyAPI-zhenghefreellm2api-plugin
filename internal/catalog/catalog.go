// Package catalog 将真实模型目录快照保存到实例状态目录，供上游临时失败时恢复。
package catalog

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"freetier2api-plugin/internal/logger"
)

// snapshot 保持上游快照格式兼容。
type snapshot struct {
	Vendor    string          `json:"vendor"`
	FetchedAt time.Time       `json:"fetched_at"`
	Models    json.RawMessage `json:"models"`
}

// Store 是一次操作捕获的快照目录；零值禁用持久化。
type Store struct{ dir string }

func ForStateDir(stateDir string) Store {
	if strings.TrimSpace(stateDir) == "" {
		return Store{}
	}
	return Store{dir: filepath.Join(stateDir, "models")}
}

func (s Store) Dir() string { return s.dir }

type storeKey struct{}

func WithStore(ctx context.Context, store Store) context.Context {
	return context.WithValue(ctx, storeKey{}, store)
}

func FromContext(ctx context.Context) Store {
	store, _ := ctx.Value(storeKey{}).(Store)
	return store
}

func (s Store) path(vendor string) string {
	if s.dir == "" || vendor == "" {
		return ""
	}
	return filepath.Join(s.dir, vendor+".json")
}

// Save 使用独立临时文件，写盘失败不影响实时模型结果。
func (s Store) Save(vendor string, models any) {
	target := s.path(vendor)
	if target == "" {
		return
	}
	raw, err := json.Marshal(models)
	if err != nil {
		logger.Debug("catalog：序列化 %s 模型快照失败：%v", vendor, err)
		return
	}
	if string(raw) == "null" || string(raw) == "[]" {
		return
	}
	payload, err := json.Marshal(snapshot{Vendor: vendor, FetchedAt: time.Now().UTC(), Models: raw})
	if err != nil {
		logger.Debug("catalog：封装 %s 模型快照失败：%v", vendor, err)
		return
	}
	if err := os.MkdirAll(s.dir, 0755); err != nil {
		logger.Debug("catalog：创建模型快照目录失败：%v", err)
		return
	}
	file, err := os.CreateTemp(s.dir, vendor+"-*.tmp")
	if err != nil {
		logger.Debug("catalog：创建 %s 模型快照失败：%v", vendor, err)
		return
	}
	tmp := file.Name()
	defer os.Remove(tmp)
	_, writeErr := file.Write(payload)
	closeErr := file.Close()
	if writeErr != nil {
		logger.Debug("catalog：写入 %s 模型快照失败：%v", vendor, writeErr)
		return
	}
	if closeErr != nil {
		logger.Debug("catalog：关闭 %s 模型快照失败：%v", vendor, closeErr)
		return
	}
	if err := os.Rename(tmp, target); err != nil {
		logger.Debug("catalog：落位 %s 模型快照失败：%v", vendor, err)
	}
}

// Load 仅在完整解码成功后更新调用方，损坏快照不得泄露部分模型。
func (s Store) Load(vendor string, out any) bool {
	target := s.path(vendor)
	if target == "" || out == nil {
		return false
	}
	value := reflect.ValueOf(out)
	if value.Kind() != reflect.Pointer || value.IsNil() {
		return false
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return false
	}
	var snap snapshot
	if err := json.Unmarshal(raw, &snap); err != nil || snap.Vendor != vendor || len(snap.Models) == 0 {
		return false
	}
	decoded := reflect.New(value.Elem().Type())
	if err := json.Unmarshal(snap.Models, decoded.Interface()); err != nil {
		logger.Debug("catalog：%s 模型快照结构不匹配：%v", vendor, err)
		return false
	}
	models := decoded.Elem()
	if models.Kind() != reflect.Slice || models.Len() == 0 {
		return false
	}
	value.Elem().Set(models)
	return true
}

func (s Store) LoadedAt(vendor string) time.Time {
	target := s.path(vendor)
	if target == "" {
		return time.Time{}
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return time.Time{}
	}
	var snap snapshot
	if err := json.Unmarshal(raw, &snap); err != nil || snap.Vendor != vendor {
		return time.Time{}
	}
	return snap.FetchedAt
}
