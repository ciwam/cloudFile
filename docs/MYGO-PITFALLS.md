# mygo 已知坑记录

使用 mygo（v0.11.1）过程中踩到的坑与规避方法。

## 1. ListState 每帧新建会导致列表无法滚动

**现象**：Table/List 内容超出可视区域时，触控板双指滑动画面不动（回弹）。
引擎层一切正常：滚动事件到达、hit chain 正确、`scrollBy` 确实改了偏移，
但下一帧虚拟列表布局又把偏移算回 0。

**根因**：mygo 的虚拟列表要求 `ListState` 跨帧复用**同一个对象**。
`state.born == 当前帧`（每帧新建即如此）会让 `sync` 走 "built anew" 分支，
跳过"用户滚动了多少"的折叠逻辑（`list.go` 中 `case st.scrollY != s.wroteY`），
布局每帧都把滚动位置重置回顶部。

**错误写法**（View 构建函数内新建）：

```go
Content: ui.View(func(c *ui.Context) {
    sel := -1
    state := &ui.ListState{Selected: &sel} // 每帧新建 → 不能滚
    ui.Table(c, state, cols, n, cell)
})
```

**正确写法**（state 放到 View 外，跨帧持有）：

```go
var state *ui.ListState // 随模型持有

Content: ui.View(func(c *ui.Context) {
    if state == nil {
        state = &ui.ListState{Selected: &sel}
    }
    state.Selected = &sel // Selected 指针仍可每帧指向新值
    ui.Table(c, state, cols, n, cell)
})
```

**注意**：换数据源（如进入新目录）想重置滚动位置时，把 state 置 nil 让
下一帧重建，而不是每帧新建——前者只重置一次，后者每帧都重置。

**调查方法**（可复用）：给 mygo 源码副本打 debug 日志（`replace` 指向
本地 copy），在 `internal/darwin/surface.go` 的 `scrollWheel`、`ui/input.go`
的 `scroll`、`ui/list.go` 的 `layoutList`/`sync` 分别打点，一次真机滑动
即可定位断在哪一层。

## 2. Submitted 双击帧读到上一帧的选中行（历史坑，已绕开）

行级双击用 `RowDoubleClicked()`，不要用 `Submitted()` 读选中行——
双击那一帧 `Submitted` 读到的是上一帧的选中状态，表现为"要点两次"。

## 3. navigatePane 中 win.Update 延迟一帧导致加载结果被丢弃（历史坑，已修）

在 build 帧内切换目录时，若用 `win.Update(func(){ p.cwd = dir })`，
`refreshPane` 的 `snapshotCwd` 仍读到旧目录，异步加载结果回来后与
已更新的 cwd 比对不符而被丢弃——表现为"进了目录但列表不刷新"。
应在调用点（主线程帧内）直接赋值。

## 4. cell.Clicked() 在 Table 行上永远不触发（2026-12）

**现象**：在 Table 的 cell builder 里调 `cell.Clicked()` 想检测行点击，
永远返回 false，但行确实被选中了。

**根因**：Table 的点击被行元素内建消费用于选中（`ui/list.go` 的
`listRowValueInput`），click 计数记在行 state 上，cell 的 `st.clicks`
是 0。headless Tester 模拟点击一次确认（见 docs/UI-DEBUG-WORKFLOW.md）。

**正确做法**：要"选择变化"信号，直接比较行号（`sel != p.selected`，
构建后从 `tableState.Selected` 指针读回再比）；要"行被点"信号用
`cell.RowDoubleClicked()`（读行级状态，不要求 cell 自身被点）。

## 5. 条件包裹容器会让 mygo 视作子树重建，键盘移动丢帧（2026-12）

**现象**：表格有时包在 `ui.Themed` 里、有时直接构建（同一位置二选一），
连续按 ↑↓ 移动选中会丢帧——按两下只动一下。

**根因**：元素树结构帧间不一致（有壳/无壳），mygo 把表格当成被替换
重建，ListState 的按键序列状态丢失。与坑 1 同族：ListState 及其宿主
树都必须帧间稳定。

**正确做法**：壳恒定存在，只换内容——`ui.Themed(c, nil)` 就是普通
Column，nil 主题不切换任何颜色。

**延伸**：`PointerPosition()` 会设 `flagTrackPointer`，指针移动强制
重建，可借此实现"鼠标动了就退出某状态"，但必须在同一元素上每帧调用。
