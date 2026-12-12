# UI 交互 bug 排查方法：用 mygo headless Tester 模拟输入

排查"点不动、选中不跟随、按了没反应"这类 UI 交互 bug 时，纯代码走查
容易漏掉时序问题（事件在哪一帧消费、状态何时写回）。本机 CGEvent 合成
的鼠标/键盘事件会被 SIP 过滤，无法对真实窗口自动化操作，但 mygo 自带
headless 测试驱动 `ui.NewTester`，可以在进程内完整模拟鼠标移动、点击、
按键，并直接读应用状态验证结果。2026-12 排查"键盘导航态下表格选中
卡死/丢帧"时用这个方法一次定位，本文记录完整过程与可复用的套路。

## Tester 基本用法

```go
tt := ui.NewTester(viewFn, 400, 300) // viewFn 就是应用的 build 函数

tt.Move(x, y)          // 指针移动（触发 hover 链重建）
tt.ClickAt(x, y)       // 点击 = Down + Up 两个事件
tt.Press(x, y)         // 只按下（排查 press/release 时序时用）
tt.Release(x, y)       // 只松开
tt.Key(0, ui.KeyUp)    // 发按键（0 = 无修饰键）
tt.Key(ui.Shift, ui.KeyLeft)
```

窗口不用打开、不用签名，`go run` 直接跑，可以在 main 里打印应用内部
状态（选中行号、标志位）当作断言。

## 案例：表格选中卡死与丢帧

背景：文件表格加了"键盘导航态"（kbNav）——选择变化后用 `ui.Themed`
把主题的 `SurfaceHover` 换成背景色来隐藏行悬浮灰底，鼠标移动后退出。

### 症状与逐次定位

**1. 点击选中后悬浮灰底不消失。**
代码走查以为 `cell.Clicked()` 能检测点击，headless 里一模拟就发现它
从未触发：`sel` 变了（Table 内建 press-choose），但 `Clicked()` 是 false。
读 mygo 源码（`ui/list.go` 的 `listRowValueInput`）确认——Table 的点击
被行元素内建消费用于选中，cell 上的 `Clicked()` 拿不到。**正确信号是
"选择变化"本身**（`sel != p.selected`），点击和键盘移动都会走到。

**2. 拆分 build 函数后上下键选中卡在第二行不动。**
模拟按键前先点击选中一行，再连续 `tt.Key(0, ui.KeyDown)`，发现 sel
不变。原因是拆函数时开头 `sel := *selPtr` 复制了值，表格构建期间通过
`tableState.Selected` 指针写回的新行号，在末尾提交逻辑里读的还是旧
副本。修复：构建完成后重新 `sel = *selPtr` 再比较。

**3. 修好后连续按键丢帧：按两下只动一下。**
headless 模拟"点击 → 鼠标微动 → 连续按键"，对照实验锁定根因：
- kbNav 帧用 Themed 包表格、非 kbNav 帧不包 → 元素树每帧在
  "有壳/无壳"间切换，mygo 把表格视作**被替换重建**，键盘移动序列
  丢帧（`after down2 sel=1，期望 2`）。
- 修复：Themed 壳**恒定存在**，退出 kbNav 时传 nil（nil 的 Themed
  就是普通 Column），只有主题内容切换 → `sel=2` 正常。

对照实验是关键一步：同一个复现脚本跑两份配置（壳切换 vs 壳恒定），
一次运行就分清"是 Themed 的问题还是指针查询的问题"。

### 排查套路总结

1. **先写最小复现**：把有问题的那段 build 函数（Table + Selection +
   状态标志）抄进 `ui.NewTester`，用假数据驱动。App 依赖重的部分
   （store/fs）不抄，交互逻辑才是要复现的。
2. **每帧打印状态**：build 函数里 `fmt.Printf` 标志位/行号，配合
   main 里的操作序列，一跑就能看到"哪一帧状态被谁改了"。
3. **对照实验隔离变量**：怀疑某个结构（如 Themed 壳）时，写两组
   配置各跑一遍，差异即根因。
4. **拿不准信号就查 mygo 源码**：`ui/list.go` 的 `listRowValueInput`
   （行点击/按键如何派发）、`ui/input.go` 的 `pointerDown/pointerUp`
   （press-choose 发生在 Down 而非 Up）、`ui/runtime.go` 的
   `forgetInput`（clicks 计数每帧清零）。源码里的事件时序注释很全。
5. **验证修复再上真机**：headless 里全流程断言通过（点击 → 移动 →
   连续按键 → 指针移出再按键），再让用户在真实窗口确认视觉表现。

## mygo 输入时序备忘（排查常用）

- **press-choose 发生在 Down**：行选中在指针按下时就完成，不是松开时
  （`listRowValueInput` 的 `pressPending` 分支）。
- **`st.clicks` 在 Up 后的下一帧 build 里可读**（`RowClicked()` /
  `Clicked()`），帧末 `forgetInput` 清零——所以这类查询每帧只有效一次。
- **`Element.PointerPosition()` 会设置 `flagTrackPointer`**：查询本身
  让元素追踪指针，指针移动时强制重建视图。可用来实现"鼠标动了就……"
  的检测，但注意它必须在**同一元素**上每帧调用才有稳定语义。
- **元素树结构必须帧间稳定**：有条件地包裹/不包裹容器（Themed、
  Column 等）会让 mygo 视作子树重建，ListState 的滚动、焦点、按键
  序列状态全丢。要切换样式时保持壳存在、只换内容。
- **Modal 打开时 `Context.Shortcut` 对外部一律 false**（`context.go`
  的 `insideModal` 检查）：对话框内要响应按键，检查必须写在 Modal
  的构建闭包里。

复现脚本样例见本文"Tester 基本用法"，完整案例当时的脚本结构：
`/tmp/kbnav-check/main.go`（会话结束后不保留，按本文套路 10 分钟能重写）。
