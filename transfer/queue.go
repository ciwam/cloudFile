// Package transfer 实现上传/下载的统一传输队列：任务、进度、取消。
package transfer

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/wangs/cloudFile/vfs"
)

// Logf 包级日志钩子，app 层在启动时注入（避免 transfer 反向依赖 app）。
// 未注入时不打日志。
var Logf func(format string, args ...any)

func logf(format string, args ...any) {
	if Logf != nil {
		Logf(format, args...)
	}
}

// State 任务状态。
type State string

const (
	StatePending   State = "pending"
	StateRunning   State = "running"
	StateDone      State = "done"
	StateFailed    State = "failed"
	StateCanceled  State = "canceled"
	StateVerifying State = "verifying"
	// StateInterrupted 上次退出时未完成的任务（落盘恢复），可重试
	StateInterrupted State = "interrupted"
)

// Task 一个传输任务。
type Task struct {
	ID          int
	Kind        string // "upload" | "download"
	Remote      string // 云端路径
	Local       string // 本地路径
	Size        int64
	Done        int64
	State       State
	Err         string
	Cancel      context.CancelFunc
	DeleteAfter bool // 上传成功后删本地副本（批次模式下由批次统一调度）
	Batch       int  // 所属批次 ID，0 表示无批次
	StartedAt   time.Time
	ResultETag  string // 上传完成后的云端 ETag（写穿缓存用）
	ETag        string // 下载入队时的云端 ETag 快照（断点续传校验：变了从头下）
	FinalRemote string // 上传实际落点（ConflictRename 改名后与 Remote 不同；写穿用）
	Speed       int64  // 当前瞬时速度（字节/秒，滑动窗口 2s）
}

// Queue 传输队列。
type Queue struct {
	mu         sync.Mutex
	tasks      []*Task
	nextID     int
	nextBatch  int
	fs         vfs.FS
	onChange   func()     // 主线程通知（由 app 层设置，已用 win.Update 包装）
	onTaskDone func(Task) // 任一任务到终态时回调（app 层写穿缓存/刷新视图）
	batchDone  map[int]func(failed int)
	batchSeen  map[int]int
	doneChans  map[int][]chan Task // 等待单个任务终态的订阅者（Done）

	upSlots   chan struct{} // 上传并发许可（SetConcurrency 分配）
	downSlots chan struct{} // 下载并发许可
}

func NewQueue() *Queue { return &Queue{} }

// Safego 跑 fn，panic 时记日志（stderr+文件）而不是崩进程——传输任务
// 的意外 panic 不该带走整个应用。
func (q *Queue) Safego(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logf("[队列] %s goroutine panic: %v\n%s", name, r, debug.Stack())
				fmt.Fprintf(os.Stderr, "[transfer] panic in %s: %v\n%s\n", name, r, debug.Stack())
			}
		}()
		fn()
	}()
}

// SetConcurrency 设置上传/下载并发上限（配置项接线；0 或负数用默认 3）。
// 123 盘并发 PUT 过高会触发服务端错误，必须限流。
func (q *Queue) SetConcurrency(up, down int) {
	if up <= 0 {
		up = 3
	}
	if down <= 0 {
		down = 3
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.upSlots = make(chan struct{}, up)
	q.downSlots = make(chan struct{}, down)
}

// acquire 拿一个并发许可（须在任务 goroutine 内阻塞等待）。
func (q *Queue) acquire(kind string) chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	if kind == "upload" {
		if q.upSlots == nil {
			q.upSlots = make(chan struct{}, 3)
		}
		return q.upSlots
	}
	if q.downSlots == nil {
		q.downSlots = make(chan struct{}, 3)
	}
	return q.downSlots
}

func (q *Queue) SetFS(fs vfs.FS) { q.fs = fs }

func (q *Queue) SetOnChange(fn func()) { q.onChange = fn }

// SetOnTaskDone 注册任务终态回调（app 层用它写穿缓存/刷新视图）。
func (q *Queue) SetOnTaskDone(fn func(Task)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.onTaskDone = fn
}

// taskDone 任务到终态时由 runUpload/runDownload 的状态设置路径调用：
// 投递快照给 Done 的订阅者并触发 onTaskDone 回调（锁外）。
func (q *Queue) taskDone(t *Task) {
	switch t.State {
	case StateDone:
		cost := time.Since(t.StartedAt).Round(time.Millisecond)
		logf("[队列] 完成 #%d %s %s size=%d 耗时=%s", t.ID, t.Kind, t.Remote, t.Size, cost)
	case StateFailed:
		logf("[队列] 失败 #%d %s %s err=%s", t.ID, t.Kind, t.Remote, t.Err)
	case StateCanceled:
		logf("[队列] 取消 #%d %s %s", t.ID, t.Kind, t.Remote)
	}
	q.mu.Lock()
	fn := q.onTaskDone
	var snapshot Task
	if fn != nil {
		snapshot = *t
	}
	if chans, ok := q.doneChans[t.ID]; ok {
		delete(q.doneChans, t.ID)
		for _, ch := range chans {
			ch <- *t
			close(ch)
		}
	}
	q.mu.Unlock()
	if fn != nil {
		fn(snapshot)
	}
}

// Done 返回一个 channel，任务到终态（Done/Failed/Canceled）时收到一份
// 任务快照后关闭。任务已结束则立即投递；任务记录被 ClearFinished 清掉
// 则只关闭不发送——等待方按收到值与否判断。
func (q *Queue) Done(id int) <-chan Task {
	q.mu.Lock()
	defer q.mu.Unlock()
	ch := make(chan Task, 1)
	for _, t := range q.tasks {
		if t.ID == id {
			switch t.State {
			case StateDone, StateCanceled, StateFailed:
				ch <- *t
			}
			close(ch)
			return ch
		}
	}
	if q.doneChans == nil {
		q.doneChans = map[int][]chan Task{}
	}
	q.doneChans[id] = append(q.doneChans[id], ch)
	return ch
}

func (q *Queue) notify() {
	if q.onChange != nil {
		q.onChange()
	}
}

func (q *Queue) snapshot() []Task {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Task, 0, len(q.tasks))
	for _, t := range q.tasks {
		tt := *t
		out = append(out, tt)
	}
	return out
}

// Tasks 返回任务列表拷贝。
func (q *Queue) Tasks() []Task { return q.snapshot() }

// ActiveCount 进行中的任务数。
func (q *Queue) ActiveCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, t := range q.tasks {
		if t.State == StateRunning || t.State == StatePending || t.State == StateVerifying {
			n++
		}
	}
	return n
}

// EnqueueUpload 添加上传任务（并发执行由 goroutine 直接跑，队列只记录状态）。
func (q *Queue) EnqueueUpload(local, remote string, size int64, conflict vfs.Conflict, deleteAfter bool) *Task {
	return q.EnqueueUploadBatch(local, remote, size, conflict, deleteAfter, 0)
}

// NextBatchID 分配一个新批次 ID（后续任务用它登记）。
func (q *Queue) NextBatchID() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.nextBatch++
	b := q.nextBatch
	if q.batchSeen == nil {
		q.batchSeen = map[int]int{}
	}
	q.batchSeen[b] = 0
	return b
}

// EnqueueUploadBatch 添加批次上传任务。批次内全部成功才删各任务本地副本；
// 任一失败，全批保留（DeleteAfter 语义的批量安全）。
func (q *Queue) EnqueueUploadBatch(local, remote string, size int64, conflict vfs.Conflict, deleteAfter bool, batch int) *Task {
	q.mu.Lock()
	q.nextID++
	t := &Task{ID: q.nextID, Kind: "upload", Local: local, Remote: remote, Size: size, State: StatePending, DeleteAfter: deleteAfter, Batch: batch}
	q.tasks = append(q.tasks, t)
	if batch > 0 && q.batchSeen != nil {
		q.batchSeen[batch]++
	}
	q.mu.Unlock()
	logf("[队列] 入队上传 #%d %s → %s size=%d batch=%d 删本地=%v", t.ID, local, remote, size, batch, deleteAfter)

	q.Safego("upload-run", func() {
		slots := q.acquire("upload")
		// runUpload panic 时也要释放许可并触发批次回调（Safego 只 recover
		// 不继续执行本闭包——泄漏的许可会把队列并发最终降为 0）
		defer func() {
			<-slots
			if batch > 0 {
				q.checkBatch(batch)
			}
		}()
		slots <- struct{}{} // 拿许可：超出并发的任务在此排队
		q.runUpload(t, conflict)
	})
	q.notify()
	return t
}

// EnqueueFailed 登记一个直接失败的占位任务：入队前就失败的文件（本地
// 读不到、目录创建失败）借此进批次计数，批次不会按"全部成功"假收尾。
func (q *Queue) EnqueueFailed(name string, batch int, err error) *Task {
	q.mu.Lock()
	q.nextID++
	t := &Task{ID: q.nextID, Kind: "upload", Local: name, Remote: name, State: StateFailed, Batch: batch, Err: err.Error()}
	q.tasks = append(q.tasks, t)
	if batch > 0 && q.batchSeen != nil {
		q.batchSeen[batch]++
	}
	q.mu.Unlock()
	logf("[队列] 登记 #%d 入队即失败 %s: %v", t.ID, name, err)
	q.notify()
	return t
}

// SetBatchCompletion 注册批次完成回调（failed=失败数）。
func (q *Queue) SetBatchCompletion(batch int, fn func(failed int)) {
	q.mu.Lock()
	if q.batchDone == nil {
		q.batchDone = map[int]func(failed int){}
	}
	q.batchDone[batch] = fn
	// 批次可能已经全部结束
	var done func()
	if seen := q.batchSeen[batch]; seen > 0 {
		failed := 0
		finished := 0
		for _, t := range q.tasks {
			if t.Batch == batch {
				switch t.State {
				case StateDone:
					finished++
				case StateFailed, StateCanceled:
					failed++
					finished++
				}
			}
		}
		if finished == seen {
			delete(q.batchDone, batch)
			failedCopy := failed
			done = func() { fn(failedCopy) }
		}
	}
	q.mu.Unlock()
	// 锁外调回调：fn 可能回调 Queue 的加锁方法（与 checkBatch 一致）
	if done != nil {
		done()
	}
}

// checkBatch 批次内全部到终态时触发回调。全成功时逐个删本地副本。
func (q *Queue) checkBatch(batch int) {
	q.mu.Lock()
	var fn func(int)
	failed := 0
	finished := 0
	total := q.batchSeen[batch]
	for _, t := range q.tasks {
		if t.Batch != batch {
			continue
		}
		switch t.State {
		case StateDone:
			finished++
		case StateFailed, StateCanceled:
			failed++
			finished++
		}
	}
	if total > 0 && finished == total {
		fn = q.batchDone[batch]
		delete(q.batchDone, batch)
		if failed == 0 {
			// 全部成功：删各任务本地副本（不阻塞批次回调）
			for _, t := range q.tasks {
				if t.Batch == batch && t.DeleteAfter {
					go q.trashWithRetry(t)
				}
			}
		}
	}
	q.mu.Unlock()
	if fn != nil {
		fn(failed)
	}
}

// trashWithRetry 删本地副本，确认消失为止（Finder 异步）。
func (q *Queue) trashWithRetry(t *Task) {
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(t.Local); os.IsNotExist(err) {
			return
		}
		if err := trashLocal(t.Local); err == nil {
			for i := 0; i < 20; i++ {
				time.Sleep(500 * time.Millisecond)
				if _, err := os.Stat(t.Local); os.IsNotExist(err) {
					return
				}
			}
		} else {
			fmt.Fprintf(os.Stderr, "[transfer] trash %s: %v\n", t.Local, err)
		}
		time.Sleep(time.Second)
	}
	q.setTask(t.ID, func(t2 *Task) { t2.Err = "上传成功但删除本地失败" })
}

// EnqueueDownload 添加下载任务。同一 (云端路径, 本地落点) 已有进行中的
// 任务（排队/传输/校验中）时直接返回既有任务——重复入队（连点两次下载、
// 目录+单文件混合选择）会产生两个 goroutine 同时写同一文件互相覆盖。
// etag 是入队时的云端快照（断点续传校验用，可为空）。
func (q *Queue) EnqueueDownload(remote, local string, size int64) *Task {
	return q.EnqueueDownloadETag(remote, local, size, "")
}

func (q *Queue) EnqueueDownloadETag(remote, local string, size int64, etag string) *Task {
	q.mu.Lock()
	for _, t := range q.tasks {
		if t.Kind == "download" && t.Remote == remote && t.Local == local {
			switch t.State {
			case StatePending, StateRunning, StateVerifying:
				q.mu.Unlock()
				logf("[队列] 去重 #%d（同目标已在下载中），复用既有任务", t.ID)
				return t
			}
		}
	}
	// 落点去重：不同云端路径的同名文件下载到同一本地目录时，两个任务
	// 会并发写同一个 .part 交错产生损坏数据——后到的落点改为 name(1).ext。
	for _, t2 := range q.tasks {
		if t2.Kind == "download" && t2.Local == local {
			switch t2.State {
			case StatePending, StateRunning, StateVerifying:
				local = uniqueLocalPath(local)
			}
		}
	}
	q.nextID++
	t := &Task{ID: q.nextID, Kind: "download", Remote: remote, Local: local, Size: size, State: StatePending, ETag: etag}
	q.tasks = append(q.tasks, t)
	q.mu.Unlock()
	logf("[队列] 入队下载 #%d %s → %s size=%d", t.ID, remote, local, size)

	q.Safego("download-run", func() {
		slots := q.acquire("download")
		slots <- struct{}{}
		q.runDownload(t)
		<-slots
	})
	q.notify()
	return t
}

func (q *Queue) setTask(id int, fn func(*Task)) {
	q.mu.Lock()
	for _, t := range q.tasks {
		if t.ID == id {
			fn(t)
			break
		}
	}
	q.mu.Unlock()
	q.notify()
}

func (q *Queue) runUpload(t *Task, conflict vfs.Conflict) {
	// Pending 期间被取消：拿到许可后看到已取消，直接退出不执行
	q.mu.Lock()
	if t.State == StateCanceled {
		q.mu.Unlock()
		return
	}
	q.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	q.setTask(t.ID, func(t2 *Task) {
		t2.State = StateRunning
		t2.Cancel = cancel
		t2.StartedAt = time.Now()
	})
	go q.watchStall(t.ID, cancel)

	f, err := os.Open(t.Local)
	if err != nil {
		q.fail(t.ID, err)
		return
	}
	defer f.Close()

	progress := &progressReader{r: f, total: t.Size, onProgress: func(done int64, sp int64) {
		q.setTask(t.ID, func(t2 *Task) { t2.Done = done; t2.Speed = sp })
	}}
	info, err := q.fs.Put(ctx, t.Remote, progress, t.Size, conflict)
	if err != nil {
		// PUT 半途失败/取消会在云端留下不完整文件。安全判断：只有
		// Rename/跳过策略（云端路径是本任务新建的）才清理残留——
		// Overwrite 语义下路径上可能是用户原有文件，删了会误伤。
		// 覆盖语义的半截文件靠大小校验挡（Put 返回错误）。
		//
		// 校验大小不一致（err != nil 且云端已有内容）时 Rename 语义
		// 下该路径也是本任务创建的，可清。
		if conflict != vfs.ConflictOverwrite {
			go q.cleanupRemote(t.Remote, err)
		}
		if ctx.Err() != nil {
			q.setTask(t.ID, func(t2 *Task) { t2.State = StateCanceled })
			q.taskDone(t)
			return
		}
		q.fail(t.ID, err)
		q.taskDone(t)
		return
	}
	if info == nil { // skip
		q.setTask(t.ID, func(t2 *Task) { t2.State = StateCanceled; t2.Err = "已跳过（云端同名）" })
		q.taskDone(t)
		return
	}
	// 校验（Put 内部已做大小校验；ETag 可用时云端返回）
	q.setTask(t.ID, func(t2 *Task) {
		t2.State = StateVerifying
		t2.Done = t2.Size
		t2.ResultETag = info.ETag
		t2.FinalRemote = info.Path // ConflictRename 改名后与 Remote 不同
	})
	q.setTask(t.ID, func(t2 *Task) {
		t2.State = StateDone
		t2.Done = t2.Size
	})
	q.taskDone(t)
	// 删除本地副本由批次（checkBatch）统一调度：批次全成功才删，
	// 单任务 DeleteAfter 在批次外（batch==0）时此处直接删
	if t.DeleteAfter && t.Batch == 0 {
		go q.trashWithRetry(t)
	}
}

func (q *Queue) runDownload(t *Task) {
	q.mu.Lock()
	if t.State == StateCanceled {
		q.mu.Unlock()
		return
	}
	q.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	q.setTask(t.ID, func(t2 *Task) {
		t2.State = StateRunning
		t2.Cancel = cancel
		t2.StartedAt = time.Now()
	})
	go q.watchStall(t.ID, cancel)
	// 123 盘 CDN 实测：连接可能提前 EOF（截断）。downloadOnce 写满才
	// 落盘改名，err==nil 即已完整；err 非 nil 时重试（续传从断点继续）
	const maxAttempts = 3
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			q.setTask(t.ID, func(t2 *Task) { t2.State = StateCanceled })
			q.taskDone(t)
			return
		}
		err := ctx.Err()
		if err == nil {
			_, err = q.downloadOnce(ctx, t)
		}
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			q.setTask(t.ID, func(t2 *Task) { t2.State = StateCanceled })
			q.taskDone(t)
			return
		}
		if attempt == maxAttempts {
			q.fail(t.ID, err)
			q.taskDone(t)
			return
		}
		logf("[队列] #%d 第 %d 次下载未完成（%v），重试", t.ID, attempt, err)
		time.Sleep(time.Duration(attempt) * time.Second)
	}
	q.setTask(t.ID, func(t2 *Task) { t2.State = StateDone; t2.Done = t2.Size })
	q.taskDone(t)
}

// downloadOnce 单次下载尝试，返回本尝试新写入的字节数。半成品文件
// （.part 后缀）保留作断点：磁盘上有 part 且云端支持 Range 时从已下
// 字节续传；云端文件已变（ETag 不符）或 Range 不可用时从头重下。
func (q *Queue) downloadOnce(ctx context.Context, t *Task) (int64, error) {
	partPath := t.Local + ".part"
	var have int64
	if st, err := os.Stat(partPath); err == nil && t.Size > 0 && st.Size() < t.Size {
		have = st.Size()
	}
	// 续传前提：云端文件还是当初要下的那个（ETag 与入队时一致）。
	// 快照来自入队时的目录列表；没有 ETag（后端不提供）不续传——安全优先。
	rc, resumedOK, err := q.openResume(ctx, t, have)
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	if err := os.MkdirAll(filepath.Dir(t.Local), 0o755); err != nil {
		return 0, err
	}
	resumed := resumedOK
	if resumed {
		logf("[队列] 续传 #%d %s 从 %d/%d 字节", t.ID, t.Remote, have, t.Size)
	}
	// 续传：追加写半成品；从头：覆盖写（清掉旧 part）
	var dst *os.File
	if resumed {
		dst, err = os.OpenFile(partPath, os.O_WRONLY|os.O_APPEND, 0o644)
	} else {
		dst, err = os.Create(partPath)
	}
	if err != nil {
		return 0, err
	}
	// 已传字节含半成品基数（进度条连续）
	base := have
	pr := &progressReader{r: rc, total: t.Size - base, onProgress: func(done int64, sp int64) {
		q.setTask(t.ID, func(t2 *Task) { t2.Done = base + done; t2.Speed = sp })
	}}
	n, copyErr := io.Copy(dst, pr)
	closeErr := dst.Close()
	if copyErr != nil {
		return n, copyErr // part 保留，下次续传
	}
	if closeErr != nil {
		// close 时 flush 失败（磁盘满等）：数据没真正落盘，绝不能当
		// 完整处理（rename 成正式文件会产出截断却标"完成"的文件，
		// 回迁场景会误删云端）。part 保留，下次续传/重试覆盖
		return n, fmt.Errorf("写入落盘失败: %w", closeErr)
	}
	if base+n != t.Size {
		// CDN 截断：part 保留续传
		return n, fmt.Errorf("下载不完整: 累计 %d / %d 字节", base+n, t.Size)
	}
	// 下载完整：落成正式文件（绝不静默覆盖：已有同名自动改名）
	local := t.Local
	if _, err := os.Stat(local); err == nil {
		local = uniqueLocalPath(local)
	}
	if err := os.Rename(partPath, local); err != nil {
		return n, err
	}
	if local != t.Local {
		q.setTask(t.ID, func(t2 *Task) { t2.Local = local })
	}
	return n, nil
}

// openResume 打开下载流：have>0 且后端支持 Range 时从偏移续传，否则
// 整文件下载。云端文件已变（ETag 与入队时不符）删旧 part 从头下。
// openResume 返回下载 reader；resumedOK 为 false 表示已决定从头下载
// （调用方应以覆盖模式写 part）。
func (q *Queue) openResume(ctx context.Context, t *Task, have int64) (rc io.ReadCloser, resumedOK bool, err error) {
	if have <= 0 {
		f, oerr := q.fs.Open(ctx, t.Remote)
		if oerr != nil {
			return nil, false, oerr
		}
		return f, false, nil
	}
	// 下载期间文件被其他端修改的不能续传（拼接出来是错的）。入队快照
	// 带 ETag 时与云端现值比对；云端/快照任一侧没有 ETag（无法确认是
	// 否还是原文件）不冒进——从头下，安全优先。
	if t.ETag != "" {
		st, err := q.fs.Stat(ctx, t.Remote)
		if err != nil {
			return nil, false, err
		}
		if st.ETag != "" && st.ETag != t.ETag {
			logf("[队列] #%d 云端文件已变（ETag 不符），从头下载", t.ID)
			_ = os.Remove(t.Local + ".part")
			f, oerr := q.fs.Open(ctx, t.Remote)
			if oerr != nil {
				return nil, false, oerr
			}
			return f, false, nil
		}
		if st.ETag == "" {
			logf("[队列] #%d 云端未返回 ETag，无法确认文件未变，从头下载", t.ID)
			_ = os.Remove(t.Local + ".part")
			f, oerr := q.fs.Open(ctx, t.Remote)
			if oerr != nil {
				return nil, false, oerr
			}
			return f, false, nil
		}
	} else {
		// 快照没有 ETag：无法校验，续传可能拼出损坏数据
		logf("[队列] #%d 快照无 ETag 无法校验一致性，从头下载", t.ID)
		_ = os.Remove(t.Local + ".part")
		f, oerr := q.fs.Open(ctx, t.Remote)
		if oerr != nil {
			return nil, false, oerr
		}
		return f, false, nil
	}
	rr, ok := q.fs.(vfs.RangeReader)
	if !ok {
		f, oerr := q.fs.Open(ctx, t.Remote)
		if oerr != nil {
			return nil, false, oerr
		}
		return f, false, nil
	}
	rrc, rerr := rr.OpenRange(ctx, t.Remote, have)
	if rerr != nil {
		// Range 不可用：退回整文件，旧 part 作废
		logf("[队列] #%d 续传不可用（%v），从头下载", t.ID, rerr)
		_ = os.Remove(t.Local + ".part")
		f, oerr := q.fs.Open(ctx, t.Remote)
		if oerr != nil {
			return nil, false, oerr
		}
		return f, false, nil
	}
	return rrc, true, nil
}

// uniqueLocalPath 生成 name(1).ext、name(2).ext……第一个不存在的本地路径。
func uniqueLocalPath(path string) string {
	dir, name := filepath.Split(path)
	ext := ""
	base := name
	if j := strings.LastIndex(name, "."); j > 0 {
		ext, base = name[j:], name[:j]
	}
	for n := 1; n < 1000; n++ {
		candidate := filepath.Join(dir, fmt.Sprintf("%s(%d)%s", base, n, ext))
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			return candidate
		}
	}
	return path
}

func (q *Queue) fail(id int, err error) {
	q.setTask(id, func(t *Task) { t.State = StateFailed; t.Err = err.Error() })
}

// stallTimeout 传输停滞看门狗：Done 字节持续这么久无增长视为连接停滞
// （不断开也不出数据），任务置失败。慢但活跃的传输不受影响（只要在
// 动就重置计时）。设 90s：CDN 偶发慢速段 + 校验间隙不误伤。
var (
	stallTimeout = 90 * time.Second
	stallSample  = func() time.Duration { return 10 * time.Second } // 测试可缩
)

// watchStall 看门狗 goroutine：每 10s 采样任务 Done，连续 limit 个采样
// 点无增长则判定连接停滞，取消任务（ctx 取消让 run 以失败收尾）。
// 刚入队未开始跑的任务不算（State 未到 Running 直接退出等下一轮）。
func (q *Queue) watchStall(id int, cancel context.CancelFunc) {
	sample, limit := stallSample(), int(stallTimeout/stallSample())
	last, idle := int64(-1), 0
	for {
		time.Sleep(sample)
		q.mu.Lock()
		var done int64
		running := false
		for _, t := range q.tasks {
			if t.ID == id {
				done = t.Done
				switch t.State {
				case StateRunning, StateVerifying:
					running = true
				}
				break
			}
		}
		q.mu.Unlock()
		if !running {
			return // 已终态或尚未开跑
		}
		if done != last {
			last, idle = done, 0
			continue
		}
		idle++
		if idle >= limit {
			logf("[队列] #%d 超过 %v 无进展，判定连接停滞，取消", id, stallTimeout)
			cancel()
			return
		}
	}
}

// cleanupRemote 上传失败/取消后删除云端残留（不完整文件）。只在非
// Overwrite 语义下调用（Rename 语义下该路径是本任务新建的）。失败仅记
// 日志——删不掉的残留比误删安全。
func (q *Queue) cleanupRemote(remote string, cause any) {
	if q.fs == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// 残留判定：云端文件大小与任务大小不符（半截）才删；大小一致说明
	// 实际已传完（校验误报），保留
	st, err := q.fs.Stat(ctx, remote)
	if err != nil {
		return // 本来就不存在（PUT 根本没到服务端），无需清理
	}
	if st.Size == q.taskSizeOf(remote) {
		logf("[队列] 残留检查 %s：云端大小一致，保留", remote)
		return
	}
	if err := q.fs.Delete(ctx, remote); err != nil {
		logf("[队列] 清理上传残留失败 %s: %v（可手动删除）", remote, err)
		return
	}
	logf("[队列] 已清理上传残留 %s（%v）", remote, cause)
}

// taskSizeOf 按远端路径查任务声明大小。
func (q *Queue) taskSizeOf(remote string) int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, t := range q.tasks {
		if t.Remote == remote && t.Size > 0 {
			return t.Size
		}
	}
	return -1
}

// Cancel 取消任务。Running 上下文取消；Pending（还没拿到并发许可）直接
// 标记取消——runUpload/runDownload 拿到许可后看到已取消即退出，不用等
// 真正开始。
func (q *Queue) Cancel(id int) {
	q.mu.Lock()
	for _, t := range q.tasks {
		if t.ID != id {
			continue
		}
		switch {
		case t.State == StatePending:
			t.State = StateCanceled
			t.Err = "已取消"
			q.mu.Unlock()
			go func(t *Task) {
				q.taskDone(t)
				if t.Batch > 0 {
					q.checkBatch(t.Batch)
				}
			}(t)
			q.notify()
			return
		case t.Cancel != nil:
			cancel := t.Cancel
			q.mu.Unlock()
			cancel()
			return
		}
		q.mu.Unlock()
		return
	}
	q.mu.Unlock()
}

// CancelBatch 取消整批：Pending 的直接取消，Running 的逐个 ctx 取消。
func (q *Queue) CancelBatch(batch int) {
	q.mu.Lock()
	var cancels []context.CancelFunc
	var pendings []*Task
	for _, t := range q.tasks {
		if t.Batch != batch {
			continue
		}
		switch {
		case t.State == StatePending:
			pendings = append(pendings, t)
		case t.Cancel != nil:
			cancels = append(cancels, t.Cancel)
		}
	}
	for _, t := range pendings {
		t.State = StateCanceled
		t.Err = "已取消"
	}
	q.mu.Unlock()
	for _, t := range pendings {
		tt := t
		q.Safego("pending-cancel-done", func() {
			q.taskDone(tt)
			q.checkBatch(batch)
		})
	}
	for _, c := range cancels {
		c()
	}
	if len(pendings) > 0 || len(cancels) > 0 {
		q.notify()
	}
}

// Retry 重新入队一个失败/中断的任务（同参数，新 ID）。中断任务的
// DeleteAfter 不保留（批次语义跨会话不可靠，见 Restore）。返回新任务；
// 找不到原任务或其状态不可重试时返回 nil。
func (q *Queue) Retry(id int) *Task {
	q.mu.Lock()
	var src *Task
	for _, t := range q.tasks {
		if t.ID == id && q.retryable(t) {
			tt := *t
			src = &tt
			break
		}
	}
	q.mu.Unlock()
	if src == nil {
		return nil
	}
	logf("[队列] 重试 #%d %s", id, src.Remote)
	if src.Kind == "upload" {
		deleteAfter := src.DeleteAfter && src.State == StateFailed
		return q.EnqueueUploadBatch(src.Local, src.Remote, src.Size, vfs.ConflictRename, deleteAfter, src.Batch)
	}
	return q.EnqueueDownloadETag(src.Remote, src.Local, src.Size, src.ETag)
}

// StatesByID 返回指定任务 ID 的状态拷贝（找不到的 ID 不在结果里）。
func (q *Queue) StatesByID(ids []int) map[int]Task {
	q.mu.Lock()
	defer q.mu.Unlock()
	want := make(map[int]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	out := make(map[int]Task, len(ids))
	for _, t := range q.tasks {
		if want[t.ID] {
			out[t.ID] = *t
		}
	}
	return out
}

// ClearFinished 清除已完成/已取消/已失败的任务记录。
func (q *Queue) ClearFinished() {
	q.mu.Lock()
	var keep []*Task
	for _, t := range q.tasks {
		switch t.State {
		case StateDone, StateCanceled, StateFailed, StateInterrupted:
		default:
			keep = append(keep, t)
		}
	}
	q.tasks = keep
	q.mu.Unlock()
	q.notify()
}

// ActiveSnapshot 返回未到终态的任务快照（退出落盘用）。
func (q *Queue) ActiveSnapshot() []Task {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []Task
	for _, t := range q.tasks {
		switch t.State {
		case StateDone, StateCanceled, StateFailed, StateInterrupted:
		default:
			out = append(out, *t)
		}
	}
	return out
}

// Restore 把上次退出未完成的任务以"中断"状态放回队列（不自动执行，
// 用户在传输面板逐个重试）。ID 继续递增不冲突；中断任务不参与批次回调
// ——批次语义（全成才删本地）跨会话不可靠，恢复任务的 DeleteAfter 失效。
func (q *Queue) Restore(saved []Task) {
	q.mu.Lock()
	for _, st := range saved {
		if st.Kind != "upload" && st.Kind != "download" {
			continue
		}
		if st.State == StateDone || st.State == StateCanceled {
			continue
		}
		q.nextID++
		t := &Task{
			ID: q.nextID, Kind: st.Kind, Remote: st.Remote, Local: st.Local,
			Size: st.Size, State: StateInterrupted, Err: "上次退出时中断",
			Batch: 0, StartedAt: st.StartedAt, ETag: st.ETag,
		}
		q.tasks = append(q.tasks, t)
		logf("[队列] 恢复中断任务 #%d %s %s", t.ID, t.Kind, t.Remote)
	}
	q.mu.Unlock()
	q.notify()
}

// Retry 扩展：中断状态也可重试。
func (q *Queue) retryable(t *Task) bool {
	return t.State == StateFailed || t.State == StateInterrupted
}

// TrashLocal 把本地文件/目录移入废纸篓（macOS 废纸篓 / Windows 回收站）。
func TrashLocal(path string) error {
	return trash(path)
}

func trashLocal(path string) error {
	return trash(path)
}

type progressReader struct {
	r          io.Reader
	total      int64
	done       int64
	onProgress func(int64, int64) // (已传字节, 瞬时速度字节/秒)
	lastTick   time.Time
	// 瞬时速度：滑动窗口（最近 2s 的字节数/时间），全程平均在长任务上失真
	winDone  int64
	winStart time.Time
}

func (p *progressReader) Read(b []byte) (int, error) {
	if p.r == nil {
		return 0, io.EOF
	}
	n, err := p.r.Read(b)
	p.done += int64(n)
	now := time.Now()
	if p.winStart.IsZero() {
		p.winStart = now
	}
	p.winDone += int64(n)
	if p.onProgress != nil {
		// 定期上报滑动窗口进度；Read 返回 err（含 io.EOF）时立即上报，
		// 否则最后 100ms 内的尾部进度不上报，进度条停在 99%
		if time.Since(p.lastTick) > 100*time.Millisecond || err != nil {
			p.lastTick = now
			p.onProgress(p.done, p.speed())
		}
	}
	return n, err
}

// speed 当前瞬时速度（字节/秒）：滑动窗口最近 2s 的平均。窗口不足
// 250ms 时返回 0（刚开始，样本太少）。
func (p *progressReader) speed() int64 {
	if p.winStart.IsZero() {
		return 0
	}
	secs := time.Since(p.winStart).Seconds()
	if secs < 0.25 {
		return 0
	}
	if secs > 2 {
		// 窗口超过 2s：只取最近 2s 的增量——重置窗口起点，保留比例
		frac := 2 / secs
		p.winDone = int64(float64(p.winDone) * frac)
		p.winStart = time.Now().Add(-2 * time.Second)
		secs = 2
	}
	return int64(float64(p.winDone) / secs)
}

var _ = fmt.Sprintf
var _ = strings.TrimSpace
