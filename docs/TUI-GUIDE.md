# Ori TUI 设计与实现指南

本文档记录 `cmd/ori` 中交互式 TUI 的实现约定。它不是通用 Bubbletea
教程，而是维护 `ori agent`、onboarding wizard 和相关终端渲染代码时应遵守的
项目指南。

Ori 的 TUI 当前基于 Charm 生态：

```go
github.com/charmbracelet/bubbletea    // Elm-style TUI runtime
github.com/charmbracelet/bubbles      // textinput 等组件
github.com/charmbracelet/lipgloss     // 终端样式和显示宽度计算
github.com/charmbracelet/glamour      // Markdown 渲染
```

## 设计思想

### Bubbletea：Elm-style 数据流

Bubbletea 采用 Model-Update-View 数据流。Ori 的实现使用 Go 指针 receiver，
因此不是严格不可变模型；实际约定是：状态变更集中在 `Update`，副作用通过
`tea.Cmd` 或明确封装的打印函数执行，`View` 保持只读渲染。

```
┌─────────────────────────────────────────────────────┐
│                     Elm 架构                         │
├─────────────────────────────────────────────────────┤
│                                                     │
│   ┌─────────┐    ┌──────────┐    ┌──────────────┐   │
│   │  用户   │───▶│  Update  │───▶│    View      │   │
│   │  输入   │    │   函数   │    │   (渲染)     │   │
│   └─────────┘    └──────────┘    └──────────────┘   │
│                      │                              │
│                      ▼                              │
│               ┌──────────┐                          │
│               │  Model   │                          │
│               │  (状态)  │                          │
│               └──────────┘                          │
│                                                     │
└─────────────────────────────────────────────────────┘
```

**核心概念：**

| 概念 | 说明 |
|------|------|
| **Model** | 应用程序的全部状态（唯一数据源） |
| **Update** | 处理消息，更新 Model，并返回后续命令 |
| **View** | 根据当前 Model 渲染界面，不做 IO |
| **Msg** | 用户输入、runtime event、outbound message、计时器 tick |
| **Cmd** | 延迟执行副作用，例如 tick、quit |

**设计原则：**
- **单向数据流**：数据总是从 Model → View，事件通过 Msg 回传到 Update
- **集中状态转换**：runtime event、键盘输入、spinner tick 都在 `Update` 中转换为 Model 状态
- **View 只读**：除缓存字段外，`View` 不应触发业务状态变化或外部副作用
- **副作用显式化**：退出程序、定时 tick 都通过 `tea.Cmd` 返回；可见输出进入 transcript viewport，不绕到终端历史区

### Bubbles：只用于必要组件

Bubbles 提供可嵌入的 UI 组件。Ori 当前主要使用 `textinput` 和 `viewport`，
不要为了简单状态引入额外组件；只有当组件能明显减少复杂交互代码时再使用。

| 组件 | 用途 |
|------|------|
| `textinput` | `ori agent` 输入行、onboarding 字段编辑 |
| `list` | 可滚动菜单或选择器，当前主 TUI 未使用 |
| `textarea` | 多行文本输入 |
| `progress` | 进度条 |
| `spinner` | 加载动画 |
| `table` | 表格 |
| `pager` | 分页器 |
| `viewport` | 可滚动视口 |

---

## 最小 Bubbletea 示例

```go
package main

import (
    "fmt"
    "github.com/charmbracelet/bubbletea"
)

type Model struct { count int }

func (m Model) Init() bubbletea.Cmd { return nil }

func (m Model) Update(msg bubbletea.Msg) (bubbletea.Model, bubbletea.Cmd) {
    switch msg := msg.(type) {
    case bubbletea.KeyMsg:
        switch msg.String() {
        case "q", "ctrl+c":
            return m, bubbletea.Quit
        case "+":
            m.count++
        case "-":
            m.count--
        }
    }
    return m, nil
}

func (m Model) View() string {
    return fmt.Sprintf("计数器: %d\n按 q 退出\n", m.count)
}

func main() {
    bubbletea.NewProgram(Model{count: 0}).Run()
}
```

Ori 的实际 `interactiveModel` 比这个例子多了 runtime event pump、outbound
fallback、transcript model、renderer、viewport、overlay 和 render cache。改动时
优先理解 `cmd/ori/tui_model.go`、`cmd/ori/tui_reducer.go`、`cmd/ori/tui_renderer.go`
和 `cmd/ori/tui_view.go` 的职责边界。

---

## 四条黄金法则

Ori TUI 布局和渲染的核心规则：

### 法则 1：始终计算边框

如果使用有边框的组件，高度计算时要减去边框占用的 2 行。

```
总高度: 25
- 标题栏: -3
- 状态栏: -1
- 面板边框: -2
─────────────
可用高度: 19 ✓
```

```go
func (m model) calculateLayout() (int, int) {
    contentWidth := m.width
    contentHeight := m.height

    if m.config.UI.ShowTitle {
        contentHeight -= 3 // 标题栏
    }
    if m.config.UI.ShowStatus {
        contentHeight -= 1 // 状态栏
    }

    // 关键：减去边框
    contentHeight -= 2

    return contentWidth, contentHeight
}
```

### 法则 2：显式约束长文本

不要依赖终端自动换行来控制工具详情、状态栏或固定格式 UI。Markdown 正文可以
由 glamour word wrap；工具参数、工具结果 preview、状态行必须显式截断到预算宽度。

```go
maxTextWidth := panelWidth - 4 // -2 边框, -2 内边距

func truncateString(s string, maxLen int) string {
    if len(s) <= maxLen {
        return s
    }
    return s[:maxLen-1] + "…"
}

title = truncateString(title, maxTextWidth)
```

### 法则 3：事件语义先于视觉效果

`ori agent` 的渲染来源是 `runtime.Event`。不要在 View 层猜测业务阶段；应在
`Update` 中把事件交给 reducer，转换为 transcript block/segment 状态：

- `agent_start` / `turn_start` 确保有 active assistant block，并推进状态
- `message_update` 追加 reasoning 或 text segment
- `tool_execution_start/update/end` 更新 tool segment
- `agent_end` 合并 runtime final，结束 active assistant block
- outbound fallback 只在 runtime final 没先到达时补齐最终文本

### 法则 4：使用权重而非像素

需要多区域布局时使用比例或终端宽高计算，不写死像素或列数。`ori agent` 当前
主界面是 transcript viewport + overlay + footer + input 的纵向结构；新增面板时要
重新审视高度预算、focus routing 和 viewport scroll 行为。

```go
// 聚焦面板获得更大权重 (2:1 = 66%/33%)
leftWeight, rightWeight := 2, 1
totalWeight := leftWeight + rightWeight

leftWidth := (availableWidth * leftWeight) / totalWeight
rightWidth := availableWidth - leftWidth
```

---

## Ori Agent 活动流渲染约定

`ori agent` 的交互输出不是普通日志，而是运行中的活动流。渲染层只消费
`runtime.Event`，不改变 `internal/runtime`、`internal/llm`、`internal/tool`
的事件契约。当前实现位于 `cmd/ori`：

| 文件 | 职责 |
|------|------|
| `tui_model.go` | Bubbletea model、runtime pump、transcript/viewport/focus/overlay 状态 |
| `tui_transcript.go` | transcript block/segment 数据结构与局部 mutation helper |
| `tui_reducer.go` | runtime event、command result、session replay 到 transcript 的状态转换 |
| `tui_renderer.go` | transcript 到终端文本的纯渲染 |
| `tui_view.go` | viewport shell、底部状态栏、输入框整体 View |
| `output.go` | Markdown、reasoning、参数格式化等共享 helper |
| `styles.go` | Lipgloss 样式和 spinner frames |
| `tui_renderer_test.go` | transcript renderer 的纯渲染、normal/detail、tool summary/width 等测试 |
| `tui_render_test.go` | TUI viewport、runtime event、输入路由和整体 View 行为测试 |

### 活动流分层

每次 assistant 响应由下面的 block/segment 类型组成：

1. user block：用户输入。
2. assistant block header：`✦ ori` 与 assistant 状态。
3. reasoning segment：按 transcript 顺序展示；默认只显示每段 `thinking · N lines summarized` 标题，详细视图展示该段 reasoning 尾部摘要。
4. tool segment：默认显示动作、目标和错误原因；详细视图展示参数、运行中 preview、最终 result/error。
5. text segment / final text：展示 assistant 文本。
6. command/system block：展示 slash command 结果和系统提示。
7. footer status：展示全局状态和输入框。

上面的编号描述类型层级，不代表把同类 segment 集中重排。真实渲染顺序必须以
transcript segment 顺序为准，例如 `reasoning -> tool -> reasoning -> tool -> final text`。

不要把这些层级重新合并成一段自由文本。`View()` 渲染的是 viewport 中的
transcript 快照；已完成和进行中的内容都留在 transcript 内，不通过 `printAbove`
或终端 scrollback 形成第二套可见历史。

`/sessions`、`/mcp`、`/skills`、`/config` 这类打开 overlay 的 TUI 命令不应把
plain-text fallback 同时写进 transcript；fallback 文本只服务于非 TUI 客户端。
交互模式中执行这些命令时，直接打开对应面板即可。

用户输入块不显示 `you` 标签，使用紧凑的 `› ` 前缀直接连接输入内容。这个前缀
是用户消息与 assistant / command / system block 的主要区分；不要再额外添加
全局左 padding，否则内容会显得过度缩进。Markdown、reasoning、
tool 详情等内部缩进仍由各自 renderer 负责。

### Viewport Shell 和滚动

`ori agent` 运行在 alt screen 上，启动 banner 是 transcript viewport 内容的第一段，
随对话一起滚动。普通终端屏幕的 inline 模式不适合这种整帧 viewport：帧长高的过程中
终端会把帧顶部的行挤进 scrollback，滚轮往上翻看到的是重复、残缺的旧帧，而真正的
历史只在 viewport 里。alt screen 没有 scrollback，宽度变化时 renderer 会整屏重绘，
不需要额外的清屏处理。退出时离开 alt screen，只在普通屏幕留下 `Goodbye!`。

滚轮依赖终端的 alternate scroll（DECSET 1007，iTerm2、Terminal.app、Ghostty、
kitty、WezTerm 等默认开启）：在 alt screen 上终端把滚轮转换成上下键，上下键再滚动
transcript viewport。这样不需要开启鼠标上报，原生拖选复制仍然可用。

输入行下方保留 `inputBottomMargin` 行空白，避免内容占满屏幕时输入框贴底。overlay、
slash-command 候选和 "new transcript output below" 提示不计入 viewport 高度；它们
会把帧撑高时，`View()` 从 viewport 输出顶部裁掉多余的行，保证输入行位置不变。

滚动路由遵守下面的规则：

- `PageUp` / `PageDown` 总是滚动 transcript viewport，并把焦点切到 transcript。
- 上下键在没有 slash-command 候选需要移动时作为滚动 fallback；等待模型响应时也可滚动。
- 滚轮经终端 alternate scroll 转成上下键滚动 viewport；不启用 Bubble Tea 鼠标上报，避免鼠标拖选被 TUI 捕获而无法复制终端文本。
- overlay 打开时，面板按键先交给 overlay，不滚背后的 transcript。

viewport 高度不是固定填满屏幕。`tui_view.go` 记录终端可用上限
`viewportMaxHeight`，每次 transcript 内容变化后用内容行数重新计算当前高度：
内容少时只占实际高度，内容增长时逐步挤占屏幕，超过上限后才在 viewport 内滚动。
这避免一行输入回车后直接清出整屏空白。

### Reasoning 摘要

Reasoning 默认不全量展示。完整 reasoning 保留在 transcript reasoning segment
中；runtime event 和 session replay 只是写入来源之一。`/view` 只改变 renderer
对 transcript reasoning segment 的投影方式，不修改 transcript 数据：

- `normal` 默认模式保留 reasoning segment 边界和顺序，每段只显示标题：`thinking · N lines summarized`。`N` 是该 segment 内非空 reasoning 行总数。
- `detail` 详细视图同样保留 segment 顺序，并展示每段尾部摘要：live 模式展示最后 5 条非空 reasoning 行，completed/final 模式展示最后 3 条非空 reasoning 行。
- live、completed、final 的 detail 尾部摘要必须保持同一套行数和宽度处理规则。
- `/reasoning on|off` 只控制模型是否产生 reasoning；`/view normal|detail` 才控制 TUI 展示密度。

### Session Replay 顺序

`/sessions` 恢复历史时必须按持久化消息顺序重建 transcript。历史 assistant
content 应作为普通 text segment 追加，不走 live runtime 的 `setFinalText` 合并逻辑；
否则后续 final 文本会重写较早的 text segment，导致恢复视图出现“最终回复在前、工具调用在后”的错序。

### 工具调用块

默认视图用动作和目标描述工具调用。读取文件显示文件名，搜索显示关键词和范围，执行命令显示命令文本。相邻成功的同类读取或搜索可以合并；遇到错误、写入、命令、思考或回复文本就结束分组。每个失败调用单独保留一行错误原因。

```text
  ✓ Read main.go, config.go · 2 reads
  ✓ Searched for spinner in cmd/ori
  ✗ Run go test ./cmd/ori · 3s
    │ Error: [Command exited with code 1]
```

轮次结束后，普通视图把这一轮的工具调用收成一行，例如 `✓ Used 2 tools · 1 failed`，放在第一次调用的位置，调用之间的思考摘要一并收起。最近一轮在这一行末尾提示 `ctrl+o to expand`。按 Ctrl+O 展开所有已结束轮次的逐条调用，再按一次收起。正在运行的轮次始终逐条显示。

`/view detail` 按顺序显示每次调用，包含按键名排序的参数、运行中的输出预览、最终结果或错误。每个预览最多四行，超出时显示剩余行数。

### 轮次时间和交互

- 输入框上方显示当前动作及从提交开始的耗时。等待模型和工具执行时，动作名称左侧的一格点阵在上面三层旋转，底层留白。每 100 毫秒切换一帧，一秒一圈。开始输出正文后，点阵切换为静止圆点，计时继续。终端较窄时优先显示动作名称。
- 成功轮次在一分钟以内（含一分钟）时，耗时留在输入框上方，直到下一轮提交。超过一分钟时，耗时和本地完成时刻显示在回答末尾。
- 失败和中断的轮次始终在回答末尾保留状态、耗时及结束时刻。恢复会话时使用保存的时间，旧记录缺少完成时间时省略计时。
- 命令需要审批时，审批面板代替输入框，按 y 允许一次、a 本会话内允许、n 或 Esc 拒绝，其他按键不生效。
- 输入框聚焦时按 Esc 停止本轮，保留已输出内容和输入草稿。面板或对话历史聚焦时，Esc 优先退出当前编辑、面板或历史浏览。

### 宽度与缓存

渲染宽度一律来自 `renderContext.width` / `getTerminalWidth()`，并用 `lipgloss.Width`
计算 display width。新增工具详情行时要遵守：

- 不依赖终端自动换行。
- 所有 args/result/error 行在窄终端下也不能超过 terminal width。
- 长文本先归一化换行，再按 display width 截断。
- 动画 tick 仅更新底部状态行，对话历史只随内容或视图变化重绘。

### 测试要求

修改 `cmd/ori` TUI 渲染时至少运行：

```bash
go test ./cmd/ori
```

涉及 Go 代码改动时最终运行：

```bash
make fmt
make check
```

重点覆盖：

- normal 模式保留多段 reasoning 的顺序和边界，每段只显示 `thinking · N lines summarized` 标题。
- detail 模式 reasoning live/completed/final 都只显示尾部摘要。
- final response 不重复打印已流式展示的 text segment。
- session replay 不重排历史 segment；assistant content、tool call/result、后续 content 必须按持久化顺序显示。
- normal 模式工具显示紧凑摘要，相邻成功读取或搜索可以合并，错误态显示一条原因。
- detail 模式工具参数按 key 稳定排序，并渲染为多行块。
- detail 模式长工具 result 显示 preview 和隐藏行数。
- `/view normal|detail` 只改变 TUI 展示密度，不改变 `/reasoning` 模型开关。
- overlay slash command 只打开面板，不把 fallback 文本追加到 transcript。
- `EventToolExecUpdate` 更新运行中 preview。
- 工具运行态不复用 footer spinner。
- 80 列和窄终端下工具详情行不溢出。
- PageUp/PageDown 和上下键 fallback 都驱动 transcript viewport；overlay 打开时按键先交给面板。
- transcript viewport 高度随内容增长，内容少时不补满屏幕，达到终端上限后再滚动。
- 主 transcript 和底部输入区不再额外加全局 padding；用户消息用轻量输入标记区分，不显示 `you` 标签。
- 等待动效保留当前滚动位置，计时刷新不会触发新内容提示。

---

## 组件使用示例

### List 列表

```go
import "github.com/charmbracelet/bubbles/list"

type item struct { title, desc string }
func (i item) Title() string       { return i.title }
func (i item) Description() string { return i.desc }
func (i item) FilterValue() string { return i.title }

type Model struct { list list.Model }

func (m Model) Init() tea.Cmd {
    items := []list.Item{
        item{title: "文件 1", desc: "描述1"},
        item{title: "文件 2", desc: "描述2"},
    }
    m.list = list.New(items, list.NewDefaultDelegate(), 0, 0)
    return nil
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
    var cmd tea.Cmd
    m.list, cmd = m.list.Update(msg)
    return m, cmd
}
```

### TextInput 文本输入

```go
import "github.com/charmbracelet/bubbles/textinput"

type Model struct { input textinput.Model }

func (m Model) Init() tea.Cmd {
    m.input = textinput.New()
    m.input.Placeholder = "输入内容..."
    m.input.Focus()
    return textinput.Blink
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
    var cmd tea.Cmd
    m.input, cmd = m.input.Update(msg)
    return m, cmd
}

func (m Model) View() string {
    return m.input.View()
}
```

### Progress 进度条

```go
import "github.com/charmbracelet/bubbles/progress"

type Model struct { progress progress.Model }

func (m Model) Init() tea.Cmd {
    m.progress = progress.New(progress.WithScaledGradient("#61AFEF", "#98C379"))
    return nil
}

// 在 Update 中设置进度
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
    if key.Matches(msg, tea.KeySpace) {
        m.progress.SetValue(m.progress.Value() + 0.1)
    }
    return m, nil
}
```

---

## 样式系统 (Lipgloss)

```go
import "github.com/charmbracelet/lipgloss"

var panelStyle = lipgloss.NewStyle().
    Border(lipgloss.RoundedBorder()).
    Padding(1, 2).
    Foreground(lipgloss.Color("#61AFEF"))

// 在 View 中使用
func (m Model) View() string {
    return panelStyle.Render("面板内容")
}
```

**常用样式属性：**
- `Border()` - 边框样式（NormalBorder, RoundedBorder, DoubleBorder...）
- `Padding()` - 内边距
- `Margin()` - 外边距
- `Foreground()` / `Background()` - 颜色
- `Bold()` / `Italic()` / `Underline()` - 文本属性
- `Width()` / `Height()` - 尺寸约束

---

## Ori TUI 文件结构

`cmd/ori` 是 CLI/TUI 入口层，应保持薄入口，不放业务逻辑。当前 TUI 相关文件：

```text
cmd/ori/
├── cmd_agent.go       # agent 命令、配置加载、dispatcher wiring、program 启动
├── tui_model.go       # interactiveModel、runtime pump、transcript/viewport 状态
├── tui_transcript.go  # transcript block/segment model
├── tui_reducer.go     # runtime/command/session 到 transcript 的 reducer
├── tui_renderer.go    # transcript 纯渲染
├── tui_update.go      # Update、键盘输入、runtime event、finalize
├── tui_view.go        # View、viewport shell、状态栏和输入框
├── output.go          # Markdown、reasoning、参数格式化 helper
├── styles.go          # lipgloss 样式、terminal width/height、spinner frames
├── tui_renderer_test.go # renderer 纯渲染、normal/detail、tool summary/width 测试
└── tui_render_test.go   # viewport、runtime event、输入路由和整体 View 行为测试
```

新增 TUI 行为时，优先把状态转换放进 `tui_reducer.go` 或 `tui_update.go`，
把纯渲染 helper 放进 `tui_renderer.go` 或 `output.go`。不要在命令、session resume
或 runtime final 路径里直接打印终端历史；这些内容都应进入 transcript block。

---

## 常用 Tea 选项

`ori agent` 在 `View()` 里设置 `AltScreen = true`，把可见对话收敛到 transcript viewport：

```go
tea.NewProgram(m,
    tea.WithoutSignals(),
)
```

不要默认启用 Bubble Tea 鼠标上报选项。这类模式会让终端把鼠标拖选、滚轮等动作
上报给 Bubble Tea，破坏用户在普通终端屏幕中选中复制 transcript 文本的能力。
滚动 transcript viewport 使用滚轮（alternate scroll）、`PageUp` / `PageDown` 和上下键 fallback。不要把
runtime 输出重新拆回第二套打印平面，也不要在 `View()` 之外直接打印新的可见历史。

onboarding wizard 则使用替代屏幕：

```go
tea.NewProgram(m,
    tea.WithAltScreen(),
)
```

新增 TUI 入口如果用整帧 viewport 管理可见内容，就放在 alt screen 上；只有把已完成
内容交给终端 scrollback 的界面才适合 inline 模式。

---

## Bubbletea vs Bubbles 选择

| 场景 | 推荐 |
|------|------|
| 输入框、列表、进度条等标准交互组件 | Bubbles 组件 |
| 需要自定义渲染和复杂布局 | Bubbletea + Lipgloss |
| runtime event 驱动的活动流 | 自定义 Model + renderer |
| Markdown assistant 输出 | 默认使用 Glamour。以 `ori agent --markdown=false` 启动时，正文和推理保留 Markdown 原文。 |
| 固定格式工具详情 | Lipgloss + 显式截断 |

**组合使用：** 常见模式是在 Bubbletea 程序中使用 Bubbles 组件作为子模块：

```go
type Model struct {
    list   list.Model      // bubbles 组件
    input  textinput.Model // bubbles 组件
    custom string          // 自定义状态
}
```

---

## 调试技巧

1. **reasoning 又全量出现？** 检查 normal 是否只渲染每段标题、detail 是否只渲染尾部摘要。
2. **thinking 标题顺序不对？** 检查 renderer 是否仍按 transcript segment 顺序遍历，不要把多段 reasoning 合并或提前。
3. **detail 工具详情挤成一行？** 检查是否绕过了结构化 tool block renderer；normal 模式只显示动作摘要和错误原因，不展开多行详情。
4. **工具动画和底部动画混淆？** 工具运行态不能使用 `spinnerFrames`。
5. **长输出导致布局跳动？** 使用 `lipgloss.Width`、`fitLine` 和 `fitPrefixedLine` 做显式截断。
6. **最终答案重复打印？** 检查 `mergeFinalText`、runtime final 与 outbound fallback 的合并顺序。
7. **长回答时 spinner 卡顿？** 检查是否在 tick 中重复运行完整 transcript render。

---

## 参考资源

- [Bubbletea 官方文档](https://github.com/charmbracelet/bubbletea)
- [Lipgloss 文档](https://github.com/charmbracelet/lipgloss)
- [Bubbles 组件](https://github.com/charmbracelet/bubbles)
- [Charm 生态](https://charm.sh/)
