# agentloop

基于 [fantasy](https://github.com/charmbracelet/fantasy)（v0.48.2）的 Go agent 运行时：ReAct 主循环、按会话串行的 Runner、与协议无关的事件流、AG-UI 翻译、MCP 适配。

```
go get github.com/ymic-ai/agentloop
```

使用方只需要做三件事：

1. 用 fantasy 的方式定义 tool（`fantasy.AgentTool`），或者用 `mcptool` 把 MCP server 的 tool 接进来；
2. 实现 `session.Store`，把会话存到你自己的存储里；
3. 订阅事件：直接用底层事件，或者经 `agui` 翻译成 AG-UI。

## 包

| 包 | 内容 |
|---|---|
| `loop` | ReAct 主循环 `Agent.Run`：流式调用模型、并发执行工具、重试、自动压缩、重复调用检测、超长结果截断（`Agent.Spill` 存全文）、客户端工具（`ClientTool`）、工具进度（`ReportProgress`）、完整 schema（`SchemaTool`） |
| `session` | `Runner`：每个会话一个队列，空闲即起 Run，忙时排队、每步前并入；打断、软/硬取消、24h 去重、命令（`/new` `/interrupt` `/compact`）、通知、事件广播；持久化走 `Store` |
| `agui` | AG-UI 协议的三块：输入（`RunAgentInput` → 用户消息、工具结果、客户端工具）、历史（`History` 分页取原始消息转 AG-UI 消息）、流式（`Translator` 翻译会话事件，`Follower` 跟一次 Run 到结束，`SSE` 编码）；事件是类型化的 struct；规则由 `Codec` 定制 |
| `mcptool` | MCP 会话（`Connect` 支持任意 transport，`ConnectHTTP` 即 Streamable HTTP）、`Pool`（按需建连、断开重建、tools/list 缓存）、把 MCP tool 适配成 `fantasy.AgentTool`（进度、`_meta`、超时、会话失效重试、图片） |
| `fstool` | 文件工具的执行部分：`View` `ViewImage` `Write` `MultiEdit` `LS` `Glob` `Grep`。路径支持相对 cwd、`~`、`WorkAlias`（如把 `/work` 映射到 cwd）、Windows 上 Git Bash 的 `/c/` 写法；识别 UTF-8 BOM、UTF-16、GBK，写回保持原编码；打开前防 FIFO 阻塞；`Fresh` 核对写前是否看过、之后有没有被改；参数 struct 带 json 与 description，可直接用作 tool 的入参 |

## 快速上手

```go
model, _ := provider.LanguageModel(ctx, "your-model")

pool := mcptool.NewPool()
mcpTools, _ := pool.Tools(ctx, mcptool.Server{ID: "calc", URL: "http://127.0.0.1:8080/mcp"}, false)

a := &loop.Agent{
	Model:      model,
	System:     "你是……",
	Tools:      append(myTools, mcpTools...),
	Compaction: &loop.Compaction{ContextWindow: 128_000, Summarize: loop.Summarizer(model, nil, "")},
}
r := session.New(a, myStore)
defer r.Close(ctx)

http.HandleFunc("POST /agui", func(w http.ResponseWriter, req *http.Request) {
	var in agui.RunAgentInput
	json.NewDecoder(req.Body).Decode(&in)
	c := agui.Codec{}
	users, _ := c.NewUserMessages(in.Messages)

	f := c.Follow(r, in.ThreadID) // 先订阅再投递，才不会漏掉 Run 的开头
	defer f.Close()
	f.Known(in.UserMessageIDs()...)
	for _, u := range users {
		r.Send(in.ThreadID, session.Entry{ID: u.ID, Message: fantasy.NewUserMessage(u.Text()), RunID: in.RunID})
	}
	out, _ := agui.NewSSE(w)
	for e := range f.Run(req.Context(), in.RunID) {
		if e == nil {
			out.Ping()
		} else {
			out.Send(e)
		}
	}
})
```

要可靠地拿到每次 Run 的结果（比如推送到 IM），用 `Runner.OnRunEnd`；`Subscribe` 在消费慢时会丢事件（之后的第一个事件带 `Gap`）。

## Store

```go
type Store interface {
	Load(ctx context.Context, sessionID string) (msgs []fantasy.Message, contextTokens int64, err error)
	Append(ctx context.Context, sessionID string, msgs []loop.Msg) error
	Compact(ctx context.Context, sessionID string, summary fantasy.Message, tokens int64) error
	SetContextTokens(ctx context.Context, sessionID string, n int64) error
	Has(ctx context.Context, sessionID string, ids []string) (map[string]bool, error)
}
```

接口与存储介质无关，内存、SQL、KV、远程服务都可以实现。语义如下：

- 会话的生效历史 = 最近一次 `Compact` 写下的摘要（`summary.Content` 为空即只切断、不留摘要）+ 其后 `Append` 的消息；`Load` 原样返回这些消息（中断留下的半截工具调用由 loop 修补），以及最近一次记下的上下文大小。不存在的会话返回空。
- `Append` 按序追加；`Msg.ID` 在会话内唯一，`Msg.Sender` 原样保存即可。
- `Compact` 之后 `Load` 从摘要开始，上下文大小置为 `tokens`；原始消息删不删由实现决定（留着可以给前端展示完整历史）。
- `Has` 返回已经 `Append` 过的 id，用来去重。
- 同一会话的调用由 Runner 串行发出。消息用 `json.Marshal(fantasy.Message)` 就能序列化。

要给前端翻历史，再实现可选的 `session.History`：

```go
type History interface {
	History(ctx context.Context, sessionID, before string, limit int) (msgs []loop.Msg, next string, err error)
}
```

从新往旧取 `before` 之前最多 `limit` 条原始消息（带 id、不含摘要，`Compact` 之前的也要），按时间正序返回；`before` 为空即从最新开始，`next` 是取更早一页的游标、为空即到头，游标格式由实现决定。`agui.Codec.History` 在它上面转成 `HistoryPage`。

## 事件

底层事件是 `session.Event`：内嵌 `loop.Event`（`step_start`、`text_*`、`reasoning_*`、`tool_call_*`、`tool_result`、`tool_progress`、`retry`、`stale`），加上会话级的 `run_start`、`user_message`、`compacted`、`run_end`（带 usage、错误、是否取消）。事件的命名与字段照 AG-UI 设计，`MessageID` 在落库前定下、等于 `Msg.ID`，所以流式事件与历史消息的 id 一致。

`agui` 的事件都实现 `agui.Event`（`Type()` 给事件类型），`json.Marshal` 即得 AG-UI 的 JSON（带 `type`）。`Follower` 适合一个请求一个 Run 的 SSE：`Run` 只给这个 Run 的事件，到 `RUN_FINISHED` / `RUN_ERROR` 为止，`KeepAlive` 内没有事件时给 nil 供发心跳，结束事件因消费慢被丢时以会话空闲为准补发；跨 Run 的长连接（WebSocket）直接读 `Follower.C` 交给 `Translate`。

`agui.Codec` 的零值即可用；`Namespace` 决定 CUSTOM 事件名（`<ns>.retry`、`<ns>.compacted`）与工具结果 metadata 的键，`ExpandText` 识别你自己加进用户消息的文本（比如附件说明），`AcceptURL` 决定用户消息里 url 源的媒体收不收。

## 使用前提

`Runner` 的队列、去重、事件广播都在进程内，同一个会话同一时刻只能由一个 `Runner` 驱动。多实例部署时，需要按会话把请求路由到固定的实例。

## 测试

```
go test ./...
AGENTLOOP_TEST_LLM="baseURL|key|model" go test ./session -run Live -v   # openai-compat 真模型 + 内存 Store + 本地 MCP
```

## Go SDK（子进程版）

`sdk/` 是独立的 Go module（`github.com/ymic-ai/agentloop-sdk`），内嵌各平台预编译的 `agentloopd`（`cmd/agentloopd`，实现在 `internal/daemon`），每个会话启动一个 `agentloopd` 子进程，经 stdin/stdout 交换 JSON 行。适合不想引入 fantasy 等依赖、只要内存会话加远程 MCP 的场景；要自定义 `Store`、Go tool，直接用本库。`scripts/build-sdk.sh` 编出各平台的二进制后，把 `sdk/` 整个目录同步到 `github.com/ymic-ai/agentloop-sdk` 发布，发版流程和协议见 [`sdk/README.md`](sdk/README.md)。

## 许可证

[Apache-2.0](LICENSE)。`loop` 的部分代码改自 [fantasy](https://github.com/charmbracelet/fantasy)（Apache-2.0），见 [NOTICE](NOTICE)。
