# 请求体提前释放重试说明（2026-12-08）

## 状态与目标

本改动针对 Responses 流式请求的一条提前释放路径：当会话策略快照资源暂时繁忙时，保留释放回调，在后续流事件处理检查点再次尝试，而不是把一次未完成的释放当作成功。

**当前仅完成代码修改与离线验证，未部署、未重启服务、未修改线上配置。** 请求体共享预算保持 **7 GiB**。正式上线后的内存、CPU、吞吐、延迟及预算拒绝率变化尚未测量；本文不将源码层面的修正等同于生产故障已经消除。

本说明独立于 `text-cpu-optimization-20261208.md` 的三个 CPU 扫描优化。前一批测试与微基准结果不自动覆盖这里新增的 release 行为。

## 原路径的问题

`OpenAIGatewayHandler.Responses` 在符合条件的首个转发尝试上注册请求体释放回调。回调在丢弃正文前调用 `trySaveResponsesCyberBlock`，保存后续会话策略处理仍需使用的摘要键。

快照受两个既有边界限制：输入不超过 **16 MiB**，同时最多占用 **2 个快照槽**。当两个槽都被占用时，快照函数立即返回失败，而不是等待。

旧回调类型为 `func()`。即使回调因快照繁忙提前返回，服务层仍会清空 `owner.release`，并向流处理器报告该次提前释放已经完成。结果是：

1. handler 的原始正文引用和对应预算仍被正常保留；
2. 本次流后续不再尝试这条提前释放路径；
3. 这些资源继续由原有的处理结束清理路径回收。

这会在特定条件下延长正文驻留，但不是“预算已经退款、正文却仍被使用”的问题，也不足以单独证明永久内存泄漏。生产中这条分支出现的次数及其占总压力的比例尚未量化。

## 修改方案

### 1. 让释放回调报告是否真正完成

新增 `SetResponsesBodyReleaseRetryable(c, func() bool)`：

- `false`：释放尚未完成，保留回调及仍由 handler 持有的正文预算；
- `true`：handler 已完成摘要键保存、清空相关正文引用，并执行 `finishResponsesInput`；服务层才清空回调并结束重试。

既有 `SetResponsesBodyRelease(c, func())` 保留为兼容包装：原回调执行完毕后报告 `true`；传入 `nil` 仍执行退出清理。

handler 在快照繁忙或输入超过快照上限时返回 `false`。成功时，顺序仍为保存快照、完成需要正文的摘要计算、清空正文引用、清理请求输入并返还其预算，而不是仅修改计数。

### 2. 分阶段、一次性处理已完成的工作

`withResponsesUploadCommit` 分别记录两个状态：

- `uploadReleased`：上传完成与读取结束检查通过后，上传对象和本次尝试的正文引用只清理一次。后续快照重试不重复执行这一阶段。
- `echoPrepared`：后续响应仍需要的 `instructions` 回显内容，成功迁移到独立预算作用域后只准备一次。快照仍繁忙时，后续尝试不重复迁移，也不覆盖已经建立的回显清理所有者。

如果回显预算迁移尚未成功，原有迁移函数会恢复相应的预算归属。此次尝试返回 `false`，保留后续回显所需内容，后续事件可以再尝试迁移；不在失败当下执行会抹掉回显内容的退出清理。转发结束时仍通过保存的清理函数释放回显作用域。

### 3. 仅在既有流处理检查点重试

原流处理器已有 `func() bool` 检查点：首次语义输出提交之后，在后续流事件边界或输出刷新检查点调用回调，仅在返回 `true` 时停止调用。本改动利用这一机制，不新增定时器、后台 goroutine、等待队列或紧轮询。

因此，这不是保证在固定时间内发生的释放：没有后续检查点、连接结束、快照持续繁忙或其他前提始终不满足时，资源仍由正常的转发/请求结束路径清理。

## 保持不变的边界

| 边界 | 本次行为 |
|---|---|
| 快照输入上限 | 仍为 16 MiB；超限请求不会因这次改动获得提前释放。 |
| 快照并发槽 | 仍为 2 个；繁忙时立即返回，不等待、不扩大并发。 |
| handler 注册条件 | 仍限符合原条件的首个转发尝试、流式请求及对应 OpenAI 分组路径；没有扩展到后续 failover 尝试。 |
| 上传前提 | 仍要求成功的写入通知、上传 reader 已读完且没有 transport replay；保留可能仍被重试使用的正文。 |
| 语义输出前提 | 首次语义输出提交前，元数据与心跳不触发提前释放成功；不改变既有首输出前 failover 规则。 |
| 会话策略 | 仍须先保存相同的摘要键信息，不跳过会话策略所需数据。 |
| 回显与预算 | 回显成功迁移后仍由独立作用域拥有，退出时清理；正文预算只在正文所有者真正释放后返还。 |
| 全局容量配置 | 共享请求体预算保持 7 GiB，未调整 `GOMEMLIMIT`、实例配置或路由分配。 |

## 容量与效果的解释

本次修正试图缩短一部分请求的不必要驻留时间，而不是通过提高预算接纳更多同时驻留的正文。

源码在未显式配置预算时，采用 `max(1 GiB, 进程可用内存限制 / 4)`。限制检测取物理总内存、cgroup 各级限制和 `GOMEMLIMIT` 中的最小有效值。`GOMEMLIMIT=28GiB` 与自动预算 7 GiB 相吻合，但这不是 10 GiB 或 12 GiB 已经验证可用的依据。

**进程 RSS 不等于 Go 内存目标。** Go 运行时目标对应其管理且尚未归还的内存，口径为 `Sys - HeapReleased`；RSS 则是进程驻留页的另一种统计。主机可用内存也不是该进程当前共享预算的剩余额度。仅根据 RSS 或主机空闲量，不能推导增大预算后的 GC、并发和峰值内存表现。

正式效果应另行观察：预算使用峰值与拒绝计数、实际正文驻留时间、快照繁忙/超限占比、首语义输出后的释放率、Go 堆与 GC CPU、RSS，以及吞吐和尾延迟。超 16 MiB 请求、长期占用快照槽及其他路由产生的压力，不因这条重试路径自动消失。

## 独立验证结果

环境为 Windows amd64、Go 1.27.4。以下均为合成输入，不含生产请求正文。

<!-- release-verification:start -->
生产修改文件 SHA256：

- `openai_responses_upload.go`：`9f15cc7d9ee4a48d82dce03812fb396e7618d80d57172a360f8c1d2d8bb311b0`
- `openai_gateway_handler.go`：`5ce11959f73055f7ede214927d61b0fdcf9681b1de2413f656a5aca64711a3b1`

### 释放专项回归

在 `backend` 目录执行：

```sh
go test -tags=unit ./internal/service ./internal/handler \
  -run 'Test(Responses(Upload|CommittedInstructions|EarlyRelease|Snapshot)|FinishResponsesInput|OpenAI.*Instructions)' \
  -count=1 -timeout=3m -v
```

最终输出：service `ok`（5.768s），handler `ok`（0.304s），退出状态 **0**。证据：`work/body-release/modified-test.log`。

- HTTP/1.1、HTTP/2 × passthrough、transformed、guarded × 冻结旧行为、新行为，共 **12 个场景**。
- 合成请求体 **4108 字节**，预算恰好等于一份请求体。第一次快照忙时两版均保留入口预算；第二个语义输出后，旧版仍拒绝另一份完整申请，新版准入，首条流仍保持打开。
- 实际检查入口正文、preread、GetBody、attempt 和 transport 所有者的引用，而不只检查预算计数。
- 验证上游收到的上传字节 SHA256；新旧最终 SSE 字节和 usage 相同。时间字段固定，避免跨秒时钟噪声。
- echo 空值/null/有内容、迁移暂败后恢复、反复忙后取消、最终清理和重复调用均覆盖。
- 两个快照槽繁忙后释放一个槽，重新保存的策略键和原始键一致；既有超限、部分上传、写入失败、replay 和首输出前 failover 回归一并运行。

### CPU 与释放改动的合并回归

```sh
CGO_ENABLED=0 go test -json -tags=unit \
  ./internal/pkg/httputil ./internal/handler ./internal/service \
  -run 'Test.*(Lenient|Codex|StoreFalse|ReasoningReplay|LargeNativeResponses|RawInputRewrite|RequestMaxOutputTokens|Responses|RequestBody|BodyBudget)' \
  -count=1 -timeout=5m
```

| 输入源码 | 通过的 test/subtest 事件数 | 失败 | 退出状态 |
|---|---:|---:|---:|
| 原始提交的独立副本 | 3147 | 0 | 0 |
| CPU + release 修改后的源码 | 4956 | 0 | 0 |

计数包含子测试，修改版有新增用例；不是性能比较。两版各有 1 个跳过事件。测试前后校验源码哈希。证据：`work/body-release/baseline-final.*`、`modified-final.*`。

独立复测新增 retry/snapshot 用例：`go test -json -tags=unit ./internal/service ./internal/handler -run "TestResponses(UploadRetry|SnapshotRetries)" -count=5 -timeout=5m`。110 个 test/subtest 通过，0 失败，退出状态 0；四个相关源文件前后哈希一致。证据：`work/body-release/retry-repeat.*`。

### 构建及验证边界

```sh
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o server-linux-amd64 ./cmd/server
```

最终源码 Linux amd64 交叉编译退出状态 **0**，标准输出为空。证据：`work/body-release/build-final.*`。

仓库既有全量测试不是全绿，前一轮 CPU 批次的原始失败集合见 CPU 报告；本次最终全量运行、独立副本回滚与远端分支核验记录保留在交付验证文件中，不以定向通过替代全量通过。

没有执行 `-race`：当前测试环境使用 `CGO_ENABLED=0`，未配置所需的 C 编译链。没有部署和生产 A/B 测量；这些结果只证明所列路径的功能与容量归还行为，不能量化线上 503 降幅。
<!-- release-verification:end -->

## 对应源码

- `backend/internal/handler/openai_gateway_handler.go`：注册可重试回调，保留快照与输入清理顺序。
- `backend/internal/service/openai_responses_upload.go`：返回值协议、分阶段状态与退出清理。
- `backend/internal/service/openai_responses_instructions_echo.go`：回显预算迁移及内容所有权，供核对既有行为。
- `backend/internal/service/openai_gateway_passthrough.go`、`openai_gateway_response_handling.go`：既有流事件检查点。
- `backend/internal/handler/openai_responses_snapshot_retry_test.go`、`backend/internal/service/openai_responses_upload_retry_test.go`：新增验证目标，执行状态以上节最终记录为准。
