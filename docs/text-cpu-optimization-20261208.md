# text CPU 优化报告（2026-12-08）

## 状态与结论

- 本轮以 `175e7fbf925616a7a50f7eb8058813c52ba3167a` 为源码基线，在 `perf/reduce-json-rescans-20261208` 分支准备审阅。
- **分支仅供代码审阅，未部署、未重启服务，未修改线上配置。**
- 保留三个局部后端改动，目标是减少重复 JSON 字段扫描或验证；没有溯源页、前端页面、菜单或路由变更。
- 交替复测中，1 MiB `store=false` 无需改写场景耗时下降 **52.7%**，32 / 512 KiB 页面快照处理链下降 **14.8% / 14.1%**，64 KiB 无原始控制字符的 ASCII 正文归一化下降 **91.3%**。
- **仍有明确代价：需要修复原始控制字符的宽松 JSON 场景，耗时回退 6.3%–13.0%。** 本分支不是所有输入上的无条件加速。

这些百分比仅描述指定合成输入的单次微基准耗时，不代表整站 CPU 使用率下降，更不代表用户请求端到端延迟的同等下降。输入分布、请求并发、网络、计费与存储开销均未纳入此测量；本轮没有部署后的生产对照结果。

首轮采样和已撤回的 max-token 试验保留在 `docs/text-cpu-investigation-20261208.md`，其“生产函数实现不变”结论仅适用于首轮试验。

## 保留的三个生产改动

| 文件 | 改动 | 保持的行为边界 |
|---|---|---|
| `backend/internal/service/openai_gateway_request_body.go` | 在 `normalizeOpenAIAPIKeyStoreFalseReasoningReplay` 原有逐项重复键检查中，同时提取 `type`、`id`、`encrypted_content`、`summary`、`call_id`，省去多次独立 `Get` 扫描。 | 仍检查所有当前层键；重复键继续走原解码回退。缺失与显式 null、Unicode 键名、reasoning 与工具配对规则、原始数字及无需改写的字节保留逻辑不变。 |
| `backend/internal/handler/openai_page_context.go` | 页面上下文校验返回有效性和页面类型标记，同一次结果用于选择输出格式，避免再次检查同一快照的重复键并解码。 | 仍先验证再改写；普通外部上下文、线程提示、分段页面、空文本等规则不变。三个 normalizer 的调用顺序保持原样，没有跨请求或跨正文缓存。 |
| `backend/internal/pkg/httputil/body.go` | 对至少 1024 字节的正文先用有界 8 字节读取检查 C0 / DEL 原始控制字节；完全不存在时直接返回原正文。 | 小正文保留原路径；发现控制字节仍由原状态机处理。保留正文大小、取消、内存预算及释放规则，不把控制字节预检当作 JSON 合法性检查；不使用 `unsafe`。 |

宽松 JSON 快路径检查的是**原始字节**。JSON 中写作 `\n` 或 `\u000a` 的转义文本与实际换行字节不同；格式化 JSON 在字符串外的实际换行也可能触发原路径。因此，“合法 JSON”本身不足以判断是否命中快路径。

## 测量方式

- 平台：Windows amd64，Go 1.27.4。输入由测试构造，不含生产请求正文。
- 基线比较使用测试中冻结的旧实现；同一预编译测试程序同时包含旧实现与候选实现，避免把编译、依赖下载或 vet 时间计入基准。
- **实际测量使用预编译 `.test.exe`，`GOMAXPROCS=1`、`-test.cpu=1`，通过 Windows 进程亲和性固定到逻辑 CPU 8（零起始编号，掩码 `0x100`）。** 三个包串行测量，没有并发跑基准。
- 正式首轮：每个实现、每个场景运行 **6 轮，每轮 200 ms**。
- 交替复测：针对关键收益与疑似回退场景运行 **6 对，每次 300 ms**；相邻轮次交替旧→新、新→旧顺序，降低顺序和机器状态变化的影响。
- 表格采用每个实现 6 次 `ns/op` 的中位数，再计算 `100 × (新 / 旧 − 1)`。这是描述性比较，不宣称统计显著性，也不将不同输入场景平均成一个整站收益。

汇总依据为 `service-final-bench.log.json`、`handler-final-bench.log.json`、`httputil-final-bench.log.json` 和 `balanced-bench.log.json`；下列重点结果优先采用最后一个文件中的交替复测。

## 关键结果：交替复测

单位为微秒/次（μs/op）；负变化表示耗时下降，正变化表示回退。

| 场景 | 旧实现 | 新实现 | 耗时变化 |
|---|---:|---:|---:|
| Service：1 MiB，`noop_content_first` | 3336.766 | 1576.794 | **−52.7%** |
| Handler：32 KiB 页面快照，三个 normalizer 完整顺序 | 697.785 | 594.382 | **−14.8%** |
| Handler：512 KiB 页面快照，三个 normalizer 完整顺序 | 10245.985 | 8801.720 | **−14.1%** |
| HTTP：64 KiB ASCII，无原始控制字符 | 96.797 | 8.467 | **−91.3%** |
| HTTP：控制字符位于 0 | 219.742 | 234.595 | **+6.8%** |
| HTTP：控制字符位于 32768 | 211.783 | 239.258 | **+13.0%** |
| HTTP：控制字符位于 65536 | 221.174 | 235.214 | **+6.3%** |

页面快照场景的分配次数也减少：32 KiB 从 172 次降至 138 次，512 KiB 从 192 次降至 152 次。ASCII 快路径新旧均为 0 次分配；上述三个控制字符修复场景新旧均为 1 次分配，回退体现在执行时间而非新增分配次数。

### 负向与对照场景

| 场景 | 正式首轮耗时变化 | 交替复测耗时变化 |
|---|---:|---:|
| Service：1 MiB 重复键解码回退 | +11.0% | +1.3% |
| Service：16 MiB 重复键解码回退 | +12.2% | −1.3% |
| Handler：正文早期有 ASCII Unicode 转义、无候选，1 MiB | +22.9% | −0.7% |
| Handler：普通正文，1 MiB | −12.5% | +1.0% |
| HTTP：64 KiB 格式化 JSON | +4.5% | −0.8% |

这些变化说明仅看单一执行顺序容易误判；因此没有将首轮的所有下降都视为稳定收益。控制字符修复路径在交替复测后仍回退，原因是新增预检未命中快路径，随后仍须执行原有扫描与修复。当前保留该取舍供审阅；实际业务收益需要结合这类输入占比评估。

## 已撤回、未包含在本分支的候选

1. **Codex gate 改成字面量优先。** `mayContainCodexCallOutputCandidate` 的试验版本试图在字面量命中时跳过转义扫描，但早/晚 ASCII Unicode 转义加无关工具输出的大正文场景，初筛分别出现约 **+268% / +248%** 的耗时回退。已恢复 `openai_gateway_handler.go` 的原实现；本报告的最终数据不包含该重排。
2. **max-token 字段统一扫描。** `requestMaxOutputTokens` 的首轮试验虽改善缺省或尾部字段，却破坏高优先级字段在开头时的提前返回，出现严重退化。`gateway_inflight_reservation.go` 保持原实现；仅保留兼容性测试与微基准，便于后续评估。

## 验证状态

<!-- verification-results:start -->
**验证范围：本节仅记录上述三个 CPU 局部改动的验证批次。** 后续追加的请求体 release 改动需独立验证，不能继承本节的通过结论。本节结果也不表示已部署或已完成生产对照；前述控制字符路径的耗时回退仍然保留。

证据文件位于本地 `work/cpu-opt/`，包括下面列出的 `.json` 执行元数据与 `.log` 原始输出。环境为 Windows amd64、Go 1.27.4。以下包耗时取自 `go test` 的输出，不包含全部编译和启动时间。

### 定向回归：基线与 CPU 修改版均通过

执行命令为下节的 `go test -tags=unit ... -run 'Test.*(Lenient|Codex|StoreFalse|ReasoningReplay|LargeNativeResponses|RawInputRewrite|RequestMaxOutputTokens)' -count=1 -timeout=5m`。基线在独立的 `work/cpu-opt/baseline/backend` 源码副本运行，修改版在工作仓库 `backend` 运行。

| 版本 | `internal/pkg/httputil` | `internal/handler` | `internal/service` | 命令退出状态 |
|---|---|---|---|---:|
| 基线 | `ok`，0.117s | `ok`，1.019s | `ok`，7.542s | 0 |
| CPU 修改版 | `ok`，3.838s | `ok`，2.215s | `ok`，9.650s | 0 |

依据：`baseline-targeted.json/log`、`modified-targeted.json/log`。两侧测试集合并不完全相同：修改版包含新增的差分与边界用例，因此不能将这一表中的包运行时间作为性能对比。

### 有界差分 fuzz：三个目标均 PASS

每个目标设置 `-fuzztime=30s -parallel=4 -timeout=5m`，环境为 `GOMAXPROCS=4`、`CGO_ENABLED=0`。下表执行数和新语料数为各日志最后一条进度记录的累计值。

| 包 / fuzz 目标 | 执行次数 | 新增 interesting / 语料总数 | 字面结果 / 包耗时 | 退出状态 |
|---|---:|---:|---|---:|
| httputil / `FuzzNormalizeLenientScanDifferential` | 153,462 | 7 / 43 | `PASS`；`ok` 36.811s | 0 |
| handler / `FuzzCodexRescanMatchesLegacy` | 129,470 | 22 / 138 | `PASS`；`ok` 36.842s | 0 |
| service / `FuzzStoreFalseScanMatchesLegacy` | 115,435 | 125 / 133 | `PASS`；`ok` 36.854s | 0 |

依据：`httputil-fuzz-final.json/log`、`handler-fuzz-final.json/log`、`service-fuzz-final.json/log`。这些结果表示此次有界执行未报告差分失败，不等于穷尽全部输入。

### 三个相关包的全量单元测试：仍有相同失败

范围是 `internal/pkg/httputil`、`internal/handler`、`internal/service` 的全量单元测试，**不是整个仓库的 `go test ./...`**。修改版命令为 `go test -tags=unit ./internal/pkg/httputil ./internal/handler ./internal/service -count=1 -timeout=10m`。

| 版本 | httputil | handler | service | 总退出状态 |
|---|---|---|---|---:|
| 基线 | `ok`，12.886s | `FAIL`，78.887s | `FAIL`，296.069s | 1 |
| CPU 修改版 | `ok`，13.074s | `FAIL`，73.589s | `FAIL`，292.837s | 1 |

逐项对照 `baseline-unit.log` 与 `modified-full-unit.log` 的全部 `--- FAIL:` 行，失败集合一致：

1. handler：`TestGeminiCachedContentsPatch_UnsettledChargeHoldsKeyQuotaAndBalance`，失败子项为 `/balance`；两侧均在 `gemini_cached_contents_billing_test.go:701` 报告不应得到 HTTP 200。
2. service：`TestJSONOptSchemaDifferential`；两侧均在 `jsonopt_schema_differential_test.go:44` 对 `not-json` 的错误结果产生差异。
3. service：`TestCommandCodeGatewayPassesThroughCatalogProtocols`；两侧均在 `model_protocol_catalog_test.go:374` 报告布尔断言失败。

即 **3 个顶层失败、加上 1 条失败子项记录**；本次比较未观察到新增或消失的失败名称，但全量测试仍未通过。退出状态另由 `baseline-unit.exit` 和 `modified-full-unit.json` 确认。`baseline-existing-failures.log` / `modified-existing-failures.log` 中的局部复测只覆盖前两项，不能用它们代替全量失败集合；本节没有隐去第三项，也没有将既有失败归为已修复。

### Linux amd64 交叉编译通过

`linux-build.json` 记录 `GOOS=linux GOARCH=amd64 CGO_ENABLED=0`，执行 `go build -trimpath -o <产物路径>/server-linux-amd64 ./cmd/server`，**退出状态 0**，墙钟耗时 27.897s；`linux-build.log` 为空，无编译错误输出。此结果仅确认该目标的编译链接通过，不是 Linux 运行测试，也没有将产物部署到服务器。
<!-- verification-results:end -->

新增验证覆盖旧实现 oracle、逐字节输出与 changed/error 对照、nil/空切片及原缓冲区保留、Unicode/异常输入/重复键、工具回填和 reasoning 规则；HTTP 路径另覆盖全部字节值、字宽边界、预算、取消及释放行为。

## 复现命令

以下命令从仓库 `backend` 目录执行，使用 `go.mod` 要求的 Go 工具链。执行结果以上节对应批次的日志为准；后续源码变更需要重新验证。

### 定向测试与有界 fuzz

```sh
go test -tags=unit ./internal/pkg/httputil ./internal/handler ./internal/service \
  -run 'Test.*(Lenient|Codex|StoreFalse|ReasoningReplay|LargeNativeResponses|RawInputRewrite|RequestMaxOutputTokens)' \
  -count=1 -timeout=5m

GOMAXPROCS=4 CGO_ENABLED=0 go test -tags=unit ./internal/pkg/httputil -run '^$' \
  -fuzz '^FuzzNormalizeLenientScanDifferential$' -fuzztime=30s -parallel=4 -timeout=5m
GOMAXPROCS=4 CGO_ENABLED=0 go test -tags=unit ./internal/handler -run '^$' \
  -fuzz '^FuzzCodexRescanMatchesLegacy$' -fuzztime=30s -parallel=4 -timeout=5m
GOMAXPROCS=4 CGO_ENABLED=0 go test -tags=unit ./internal/service -run '^$' \
  -fuzz '^FuzzStoreFalseScanMatchesLegacy$' -fuzztime=30s -parallel=4 -timeout=5m
```

### 便捷基准入口

```sh
go test -tags=unit ./internal/service -run '^$' \
  -bench '^BenchmarkStoreFalseItemScan$' -benchmem -benchtime=200ms -count=6 -cpu=1
go test -tags=unit ./internal/handler -run '^$' \
  -bench '^BenchmarkCodexNormalization(Chain|Legacy)$' -benchmem -benchtime=200ms -count=6 -cpu=1
go test -tags=unit ./internal/pkg/httputil -run '^$' \
  -bench '^BenchmarkNormalizeLenientScan$' -benchmem -benchtime=200ms -count=6 -cpu=1
```

`-cpu=1` 控制 Go 并行度，不等于操作系统 CPU 亲和性。严格复测应把编译与测量分开，并固定进程亲和性；下面为 Windows PowerShell 模板，日志留在本地 `bench` 目录：

```powershell
New-Item -ItemType Directory -Force bench | Out-Null
go test -tags=unit -c -o bench/service.test.exe ./internal/service
go test -tags=unit -c -o bench/handler.test.exe ./internal/handler
go test -tags=unit -c -o bench/httputil.test.exe ./internal/pkg/httputil
$env:GOMAXPROCS = '1'

function Invoke-PinnedBench($Package, $Pattern, $Duration, $Count, $Label) {
    $exe = (Resolve-Path "bench/$Package.test.exe").Path
    $arguments = @('-test.run=^$', "-test.bench=$Pattern", '-test.benchmem=true',
              "-test.benchtime=$Duration", "-test.count=$Count",
              '-test.cpu=1', '-test.timeout=15m')
    $p = Start-Process -FilePath $exe -ArgumentList $arguments -PassThru -WindowStyle Hidden `
        -RedirectStandardOutput "bench/$Label.log" -RedirectStandardError "bench/$Label.err"
    try { $p.ProcessorAffinity = [IntPtr]0x100 }
    catch { $p.Kill(); throw }
    $p.WaitForExit()
    $p.Refresh()
    if ($p.ExitCode -ne 0) { throw "Benchmark failed: $Label, exit=$($p.ExitCode)" }
}

# 正式首轮：三个包依次执行，不并发。
Invoke-PinnedBench service '^BenchmarkStoreFalseItemScan$' 200ms 6 service
Invoke-PinnedBench handler '^BenchmarkCodexNormalization(Chain|Legacy)$' 200ms 6 handler
Invoke-PinnedBench httputil '^BenchmarkNormalizeLenientScan$' 200ms 6 httputil

# 交替复测示例：1 MiB service noop；其他场景同样逐个执行。
for ($round = 0; $round -lt 6; $round++) {
    $sides = if ($round % 2 -eq 0) { @('legacy','optimized') } else { @('optimized','legacy') }
    foreach ($side in $sides) {
        $pattern = '^BenchmarkStoreFalseItemScan$/^1048576$/^noop_content_first$/^' + $side + '$'
        Invoke-PinnedBench service $pattern 300ms 1 "paired-$round-$side"
    }
}
```

上述亲和性模板要求逻辑 CPU 8 可用；换用其他平台或核心时应记录新的环境，而不是直接与本表作无条件比较。Handler 的旧/新入口分别为 `BenchmarkCodexNormalizationLegacy` / `BenchmarkCodexNormalizationChain`；HTTP 的旧/新子项为 `Oracle` / `Optimized`，可按同样交替顺序复测页面快照与控制字符场景。
