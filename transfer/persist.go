// 任务状态落盘：未完成任务与传输历史存 config 目录 transfers.json，
// 退出后任务状态明确（中断的可重试），不再一关就丢。
package transfer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// persistedTask 落盘的任务字段（不含运行时句柄 Cancel/Speed）。
type persistedTask struct {
	ID          int       `json:"id"`
	Kind        string    `json:"kind"`
	Remote      string    `json:"remote"`
	Local       string    `json:"local"`
	Size        int64     `json:"size"`
	State       State     `json:"state"`
	Err         string    `json:"err,omitempty"`
	DeleteAfter bool      `json:"delete_after,omitempty"`
	Batch       int       `json:"batch,omitempty"`
	StartedAt   time.Time `json:"started_at,omitempty"`
	ETag        string    `json:"etag,omitempty"` // 下载快照（续传校验用）
}

// persistedFile 落盘文件结构：活跃任务（退出时未到终态）+ 传输历史。
type persistedFile struct {
	Active  []persistedTask `json:"active"`
	History []persistedTask `json:"history"`
}

// Store 任务状态存储（transfers.json）。Save 由队列在任务入队/终态/退出
// 时调用；Load 在启动时恢复。
type Store struct {
	mu   sync.Mutex
	path string
}

// NewStore 打开状态存储（目录不存在会创建）。
func NewStore(dir string) *Store {
	return &Store{path: filepath.Join(dir, "transfers.json")}
}

// SavePersisted 写入当前活跃任务与历史（原子上：先写临时文件再改名）。
// 由 app 层在退出时调用，传入队列快照。
func (s *Store) SavePersisted(active []Task, history []Task) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f := persistedFile{}
	for _, t := range active {
		f.Active = append(f.Active, persistTask(t))
	}
	for _, t := range history {
		f.History = append(f.History, persistTask(t))
	}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		logf("[队列] 状态序列化失败: %v", err)
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		logf("[队列] 状态写入失败 %s: %v", s.path, err)
		return
	}
	if err := os.Rename(tmp, s.path); err != nil {
		logf("[队列] 状态落盘失败 %s: %v", s.path, err)
	}
}

// LoadPersisted 读上次退出时的任务状态。文件不存在（首次启动/手动清理）
// 返回空且不报错。
func (s *Store) LoadPersisted() (active []Task, history []Task) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, nil // 首次启动无文件，正常
	}
	var f persistedFile
	if err := json.Unmarshal(data, &f); err != nil {
		logf("[队列] 状态文件损坏，忽略: %v", s.path)
		return nil, nil
	}
	for _, pt := range f.Active {
		active = append(active, taskFromPersisted(pt))
	}
	for _, pt := range f.History {
		history = append(history, taskFromPersisted(pt))
	}
	return active, history
}

// Clear 删除状态文件（历史清空时同步清理）。
func (s *Store) Clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = os.Remove(s.path)
}

func persistTask(t Task) persistedTask {
	return persistedTask{
		ID: t.ID, Kind: t.Kind, Remote: t.Remote, Local: t.Local,
		Size: t.Size, State: t.State, Err: t.Err,
		DeleteAfter: t.DeleteAfter, Batch: t.Batch, StartedAt: t.StartedAt,
		ETag: t.ETag,
	}
}

func taskFromPersisted(p persistedTask) Task {
	return Task{
		ID: p.ID, Kind: p.Kind, Remote: p.Remote, Local: p.Local,
		Size: p.Size, State: p.State, Err: p.Err,
		DeleteAfter: p.DeleteAfter, Batch: p.Batch, StartedAt: p.StartedAt,
		ETag: p.ETag,
	}
}
