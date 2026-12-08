# text CPU 调查与优化试验（2026-12-08）

> 本文记录首轮调查与已撤回的试验；后续实际优化及测量结果见《text CPU 优化报告》（`docs/text-cpu-optimization-20261208.md`）。

## 本次范围与状态

- 对运行中的文本网关做有界、只读 CPU 采样，未采集用户请求正文。
- 未部署、未重启、未修改线上配置、计费策略或业务数据。
- 一项局部优化候选经过差分测试和微基准后发现明显场景退化，已经撤回。
- **生产函数实现不变；本次只新增可复用的兼容性测试、fuzz 入口和微基准。**

## 观测结果

20 秒进程采样中，文本网关平均 CPU 使用率为 **2382.00%**，即约 **23.82 个逻辑核**。该进程并行度配置为 24；百分比按单核 100% 计算，不应理解为整机 CPU 使用率。

独立的 20 秒、49 Hz CPU 采样共取得 **22,632 个样本**，丢样 **0**。主要独占采样占比如下：

| 热点 | 独占采样占比 |
|---|---:|
| `gjson.parseSquash` | 26.72% |
| `gjson.parseString` | 11.93% |
| `gjson.validstring` | 9.07% |
| SHA-256 AVX2 实现 | 8.95% |
| `indexbytebody` | 6.55% |
| `httputil.normalizeLenientJSONRequestBody` | 3.43% |
| `bytes.Index` | 2.28% |
| `runtime.memmove` | 1.98% |

上述三个 GJSON 函数合计 **47.72%**。主要调用链是 OpenAI Responses：

| 调用链 | 累计采样占比 |
|---|---:|
| `OpenAIGatewayHandler.Responses` | 77.13% |
| `OpenAIGatewayService.Forward` | 52.90% |
| `normalizeOpenAIAPIKeyStoreFalseReasoningReplay` | 8.47% |
| `mayContainCodexCallOutputCandidate` | 7.09% |
| `openAIRequestBodyMayContainEmptyBase64InputImage` | 4.88% |
| `normalizeCodexUntrustedContext` | 4.69% |
| `requestMaxOutputTokens` | 1.96% |

累计占比包含子调用，表中数值相互重叠，不能相加。GC 后台标记相关栈累计约 1.20%，本次样本不支持将主要原因判断为 GC 风暴。SHA-256 的业务调用来源尚待进一步分解，不应据此删除完整性校验或更换为弱哈希。

**当前证据支持优先减少请求处理链中重复的 JSON 查找、遍历与验证。** 大字符串和长输入可能放大这些成本，但本次没有采集请求大小分布，因此不把此推断当作已确认的用户级归因。

采样针对运行时二进制，而本次开发基于仓库的干净源码快照；运行二进制的构建信息包含未提交变更标记，不能把两者视为逐字节一致的构建输入。

## 优化方向

1. **请求级只读解析快照。** 对同一不可变请求体共享顶层字段、输入项类型/ID/存在性以及验证结果；任何变换后必须按新版本重建。保持重复键、Unicode 转义、异常输入、工具回填、reasoning、图片和 failover 的现有语义。
2. **合并多种候选检测。** 多种工具或 bootstrap 类型可共享一次只读分类，避免每种类型重新扫完整请求。实际变换顺序与触发条件保持不变。
3. **按需解码和复制。** 仅解码确需修改的对象，并合并最终复制；不能简单把多次 `Get` 换成名称为批量的 API 就认定只有一次扫描，需检查实现和基准。
4. **独立细分哈希与内存。** 只复用同一不可变输入、同一算法、同一盐和同一作用域的摘要。RSS 不等于 Go 堆；在调整运行时参数之前先检查堆、分配率、在途请求与缓存留存。
5. **同时验证快路径。** 缺省字段、前置字段、末尾字段均要测试；单函数加速不直接换算成整站 CPU 降幅。

## 已撤回的局部候选

目标函数位于 `backend/internal/handler/gateway_inflight_reservation.go`：

```go
func requestMaxOutputTokens(body []byte) int
```

原实现按以下优先级查找五个路径：

1. `max_tokens`
2. `max_completion_tokens`
3. `max_output_tokens`
4. `generationConfig.maxOutputTokens`
5. `generation_config.max_output_tokens`

试验候选先验证 JSON，然后一次遍历提取字段，对异常输入保留旧逻辑。边界差分测试与 2,000 组确定性随机排列测试通过，但全量验证破坏了前置高优先级字段的快速返回。

### 微基准结果

环境为 Windows / AMD Ryzen 9 5900X / Go 1.27.4。输入完全由测试生成，不含生产数据；每种场景运行三次，以下为中位数。

| 输入场景 | 原实现 | 候选 | 结果 |
|---|---:|---:|---|
| 1 KiB，字段均缺省 | 2,847 ns/op | 1,180 ns/op | 候选更快 |
| 1 MiB，字段均缺省 | 2,343,712 ns/op | 1,127,176 ns/op | 候选约快 2.1 倍 |
| 16 MiB，字段均缺省 | 42,492,250 ns/op | 18,964,220 ns/op | 候选约快 2.2 倍 |
| 1 MiB，`max_output_tokens` 在末尾 | 1,355,929 ns/op | 1,125,355 ns/op | 候选略快 |
| 1 MiB，`max_output_tokens` 在开头 | 916,508 ns/op | 1,133,895 ns/op | 候选慢约 24% |
| 1 MiB，`max_tokens` 在开头 | 75.32 ns/op | 675,899 ns/op | 候选严重退化 |

**决定：撤回候选，保留原函数。** 原始业务文件恢复后与事前备份逐字节一致。此函数在生产采样中仅占约 1.96% 的累计 CPU，即使局部优化成立，也不意味着整站 CPU 能有相同比例的加速。

后续若引入请求级已验证快照，应让该函数复用上游验证结果，而不是为了局部提取再次校验全文；届时仍需完整差分及性能回归。

## 保留的测试与复现方式

测试文件：

`backend/internal/handler/gateway_inflight_tokens_scan_test.go`

覆盖字段优先级、重复字段、嵌套配置、Unicode 键名、负数、null、字符串、小数、较大数值、非对象及异常输入，并保留旧实现作为独立兼容性参考。

在 `backend` 目录使用仓库要求的 Go 工具链运行：

```sh
# 兼容性回归
go test -tags=unit ./internal/handler -run '^TestRequestMaxOutputTokens' -count=1

# 三轮基准：1 KiB / 1 MiB / 16 MiB；缺省、前置、末尾字段
go test -tags=unit ./internal/handler \
  -run '^TestRequestMaxOutputTokens' \
  -bench '^BenchmarkRequestMaxOutputTokensScan$' \
  -benchtime=80ms -count=3

# 可选：后续候选的有界差分 fuzz
go test -tags=unit ./internal/handler \
  -run '^$' -fuzz '^FuzzRequestMaxOutputTokensScanCompatibility$' -fuzztime=30s
```

本次原实现基线、试验候选以及恢复原实现后的定向回归均以退出状态 0 完成。候选被撤回的原因是性能退化，而不是兼容性测试失败。长时间 fuzz 未作为本轮完成项；最后一个命令是后续复现入口。
