# agentloop Go SDK

纯 Go 的 agentloop 客户端。SDK 内嵌了各平台预编译的 `agentloopd`，每个 `Client` 启动一个 `agentloopd` 子进程，经 stdin/stdout 交换 JSON 行。不需要 cgo，也不需要 C 编译器。

## 安装

```sh
go get github.com/ymic-ai/agentloop-sdk
go build
```

要求 Go 1.21 及以上，`CGO_ENABLED=0` 也可以，支持交叉编译。

| 平台 | 内嵌 agentloopd |
|---|---|
| linux/amd64、linux/arm64、windows/amd64 | 有 |
| 其他 | 没有，需设置 `AGENTLOOPD_PATH` |

第一次 `New` 时，内嵌的 `agentloopd` 会解压到用户缓存目录下的 `agentloop/<哈希>/`（Linux 是 `$XDG_CACHE_HOME` 或 `~/.cache`，Windows 是 `%LocalAppData%`）。如果缓存目录不存在（比如没有设置 `HOME`）、只读、不允许执行，或者平台不在上表里，就把 `agentloopd` 放到可执行的位置，再用环境变量 `AGENTLOOPD_PATH` 指过去。

## 用法

```go
client, err := agentloop.New(ctx, agentloop.Config{
	BaseURL:       "https://api.example.com/v1",
	APIKey:        "your-api-key",
	Model:         "your-model",
	System:        "You are a helpful assistant.",
	ContextWindow: 128000,
	MCPServers: []agentloop.MCPServer{{
		ID:  "tools",
		URL: "https://tools.example.com/mcp",
	}},
})
if err != nil {
	log.Fatal(err)
}
defer client.Close()

result, err := client.Run(ctx, "Hello", func(e agentloop.Event) {
	if e.Type == "text_delta" {
		fmt.Print(e.Delta)
	}
})
```

- 模型接口是 OpenAI 兼容的 Chat Completions，MCP 用 Streamable HTTP。MCP 工具列表在 `New` 时加载，之后不再变化。
- 每个 `Client` 是一个只存在内存里的会话。`Close` 或进程退出后，历史就没有了。
- `Run` 在一轮结束后返回。`onEvent` 会实时收到增量事件，比如 `text_delta`、`tool_call_start`、`tool_result`。同一个 `Client` 上的多次 `Run` 会排队，一次只跑一个。
- `ctx` 被取消时，`Run` 返回 `ctx.Err()`。本轮已经产生的消息会保留在历史里，下一轮可以接着用。取消后 10 秒内 `agentloopd` 还没结束，会被强制结束，会话历史随之丢失，之后的 `Run` 返回 `ErrKilled`，需要重建 `Client`。
- `Run` 出错时，如果模型还没产出任何消息（比如 prompt 太长或被内容过滤拦截导致 400），本轮的 prompt 不进历史；已经产出消息的，照样保留。如果是工具结果太大导致之后的请求超长，没开 `ContextWindow` 时会话会一直失败，只能重建 `Client`。
- `Close` 会结束子进程，不等正在进行的 `Run`，那次 `Run` 会返回 `ErrClosed`。
- `ContextWindow` 大于 0 时，上下文用到大约 80% 就自动压缩成一条摘要；为 0 时不压缩，历史会一直增长。

## 维护者发版

`sdk/` 在 [agentloop](https://github.com/ymic-ai/agentloop) 仓库里维护，发布到 `github.com/ymic-ai/agentloop-sdk`。

1. 在 agentloop 仓库运行 `bash scripts/build-sdk.sh`，它会交叉编译各平台的 `agentloopd`，gzip 压缩后放进 `sdk/bin/`。agentloop 仓库里 `sdk/bin/` 已加入 `.gitignore`。
2. 把 `sdk/` 下的全部文件（包括 `bin/`）同步到 agentloop-sdk 仓库，提交、打 tag、push。`bin/` 必须作为普通文件提交，不能用 Git LFS。
3. 改了 `internal/daemon` 的协议后，要同时修改 `daemon.Protocol` 和 SDK 里的 `protocol`。

已发布的 tag 会被 Go 模块代理永久缓存，发版前要确认二进制里没有编进密钥或内部地址。新增平台时，要在 `scripts/build-sdk.sh` 里加上这个平台，同时新增 `sdk/embed_<os>_<arch>.go`，并改 `embed_other.go` 的构建条件。

## 协议

`agentloopd` 从 stdin 读、往 stdout 写，每行一个 JSON：

- 输入：`{"op":"init","config":{...}}`（必须是第一行）、`{"op":"run","prompt":"..."}`、`{"op":"cancel"}`。stdin 关闭后，`agentloopd` 取消当前这一轮并退出。
- 输出：`{"type":"ready","protocol":1,"error":"..."}` 回应 init；`{"type":"event","event":{...}}` 是本轮的增量事件；`{"type":"done","result":{...},"error":"..."}` 表示本轮结束。

Linux、macOS 上 `agentloopd` 启动时把协议挪到原 stdout 的副本上，再让 stdout 指向 stderr，依赖往 stdout 打印的内容只会进 stderr；Windows 上只换掉了 `os.Stdout` 变量，事先保存了 `os.Stdout` 或直接写标准输出句柄的依赖仍会打乱协议。

## 源码

`agentloopd` 的源码在 [github.com/ymic-ai/agentloop](https://github.com/ymic-ai/agentloop)（`cmd/agentloopd`、`internal/daemon`），Apache-2.0。
