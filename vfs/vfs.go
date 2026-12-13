// Package vfs 定义统一文件系统接口，本地与云端后端（WebDAV、S3）各自实现。
package vfs

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrNotExist 目标路径不存在。
var ErrNotExist = errors.New("vfs: not exist")

// ErrExist 目标路径已存在（用于禁止覆盖的冲突语义）。
var ErrExist = errors.New("vfs: already exist")

// Conflict 上传/重命名/建目录遇同名时的处理策略。
type Conflict string

const (
	ConflictFail      Conflict = "fail" // 返回 ErrExist
	ConflictOverwrite Conflict = "overwrite"
	ConflictSkip      Conflict = "skip"   // 跳过该文件，静默不视为错误
	ConflictRename    Conflict = "rename" // 自动改名 name(1).ext
)

// Info 文件/目录元数据。
type Info struct {
	Path    string // 相对根的 POSIX 路径，目录以 / 结尾不含；根为 "."
	Name    string
	Size    int64
	IsDir   bool
	ModTime time.Time
	ETag    string // WebDAV 后端提供，本地后端为空
}

// FS 统一文件系统接口。
type FS interface {
	// Stat 单个路径的元数据；目录需存在。
	Stat(ctx context.Context, path string) (*Info, error)
	// List 列出目录的直接子项（单层），目录需存在。path 为 "." 时列根。
	List(ctx context.Context, path string) ([]Info, error)
	// Walk 递归遍历 root 之下的所有条目（不含 root 自身；根 "." 时即全部
	// 云端条目），前序遍历。用于全量索引。
	Walk(ctx context.Context, root string, fn func(Info) error) error
	// Open 读文件内容。
	Open(ctx context.Context, path string) (io.ReadCloser, error)
	// Put 上传/写入文件。conflict 决定同名策略；返回写入后的 Info（含 ETag）。
	Put(ctx context.Context, path string, r io.Reader, size int64, conflict Conflict) (*Info, error)
	// MkdirAll 递归创建目录。已存在视为成功。
	MkdirAll(ctx context.Context, path string) error
	// Rename 重命名/移动。目标存在时返回 ErrExist（由调用方决定冲突处理）。
	Rename(ctx context.Context, oldPath, newPath string) error
	// Delete 删除文件或目录（递归）。不存在返回 ErrNotExist。
	Delete(ctx context.Context, path string) error
}

// RangeReader 支持从指定偏移读取文件内容的后端实现此可选接口（断点续传
// 用）：OpenRange(ctx, path, offset) 返回从 offset 字节起到文件末尾的
// 流。后端不支持时类型断言失败，调用方退回整文件下载。
type RangeReader interface {
	OpenRange(ctx context.Context, path string, offset int64) (io.ReadCloser, error)
}
