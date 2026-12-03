# 支付网关 RPC 修复与部署

这里维护 **独立 BEpusdt 收款网关** 的补丁与只读 RPC 代理。sub2api 通过原有
EPAY 签名回调接收支付结果；这些文件不加入 `backend` Go 模块，不修改余额、
订单匹配、收款地址、报价、赠送或签名规则。合入仓库不会自动安装或重启服务。

## 文件与来源

| 文件 | 用途 |
| --- | --- |
| `rpc-proxy/rpc_failover.py` | 仅监听 loopback 的 Python RPC 代理 |
| `rpc-proxy/test_rpc_failover.py` | 44 项离线测试，使用模拟传输 |
| `rpc-proxy/config.example.json` | 无凭据的配置模板，必须复制成权限为 0600 的运行配置 |
| `rpc-proxy/payment-rpc-failover.service.example` | 非 root 的 systemd 服务模板 |
| `bepusdt/patches/b321da7-payment-rpc.patch` | 最终网关补丁，含 Go 回归测试 |
| `bepusdt/build.sh` | 下载固定上游、应用补丁、测试并构建 Linux amd64；不部署 |
| `bepusdt/payment-rpc-dependency.conf.example` | 网关对代理的 `Wants`/`After` 启动依赖 |

上游为 [v03413/BEpusdt](https://github.com/v03413/BEpusdt)，固定提交为
`b321da7bba377f8e4a5eb9809c7fcef8977a51f6`。补丁仅修改 `app/task/evm.go`、
`app/task/transfer.go`，新增 `app/task/evm_rpc.go`、`evm_rpc_test.go`、
`evm_lookback_test.go`。上游 GPL-3.0 许可保存在 `bepusdt/LICENSE.upstream`；
补丁保留上游代码的许可边界，完整上游仍从固定提交获取。

不要提交真实 RPC URL/API key、运行配置、数据库、订单或客户取证、服务器备份、
二进制、上游 tar 包和源码副本。事故目录中的 `gateway-source/` 是尚未包含最终
回溯修复的过渡副本，不能用于构建。这里保存的补丁已与最终源码逐文件核对。

## 构建与测试

代理只需要 Python 3.9+。以下命令仅运行离线测试和配置校验，不访问 RPC 或生产站点：

```sh
sh deploy/payment/test-proxy.sh
```

网关构建需要 Git、Python 3、Go 启动器和供 race 测试使用的本机 C 工具链。
构建固定使用 **Go 1.27.2**（已上线归档二进制记录的版本；上游 go.mod 最低为
1.26.2）。首次使用可能下载该工具链及 go.sum 锁定的依赖，需要网络。
构建输出目录必须是尚不存在的绝对路径，并放在仓库外：

```sh
sh deploy/payment/bepusdt/build.sh /tmp/bepusdt-payment-build
```

脚本核验上游完整提交，先 `git apply --check` 再应用补丁，执行
`go mod verify`、`go test ./app/task -run '^TestEVM' -count=1` 及相同范围的
`-race` 测试，随后以 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1`
构建 `./main`。版本为 `v1.24.1-b321da7-payment-rpc-20261203`；输出包含
`bepusdt`、`build-info.txt` 和 `checksums.txt`。构建使用 `-trimpath`、
`-buildvcs=false` 和固定 ldflags，记录实际构建产物哈希；不要求其哈希与历史
构建环境不完整的旧二进制相同。离线环境须预先备齐固定工具链及依赖。

## 部署前配置

代理采用独立服务，网关继续使用自己的数据库与回调配置。安装前保存当前网关
二进制、RPC 配置、服务文件及一致性数据库备份到服务器私有目录，记录权限和
校验值。先确定服务账户、可用 loopback 端口及回滚路径。

模板端口为 **18081**；2026-12-03 的既有部署使用 **18085**。接管现有部署时
保留实际端口，确保运行配置、网关 RPC 路由和探测命令一致，不要直接覆盖配置。
模板仅示范 BSC；需要 Ethereum/Polygon 时分别增加链配置，链 ID 为
BSC `56`、Ethereum `1`、Polygon `137`，路径名建议为 `bsc`、`ethereum`、`polygon`。
每条链填写经过验证的独立 HTTPS 节点，节点名称不得包含凭据。

`log_contracts` 默认空，表示代理不改写日志查询。启用时必须包含该链所有网关
支持的 token 合约；增加 token 必须同步更新并重启代理。最终网关补丁会直接按
已注册 token 合约过滤 `eth_getLogs`，代理不会覆盖调用方已有的 address 过滤。
不应将无余额、API key 或供应商计费问题视为代理能修复的问题。

以下是首次安装示例，须先在服务器确认 `bepusdt` 服务账户存在；不要在已有配置上
重新执行模板复制。凭据仅在服务器私有文件中填写，不通过命令行参数传递：

```sh
sudo install -d -o root -g root -m 755 /opt/payment-rpc-failover
sudo install -d -o bepusdt -g bepusdt -m 700 /etc/payment-rpc-failover
sudo install -o root -g root -m 644 deploy/payment/rpc-proxy/rpc_failover.py /opt/payment-rpc-failover/rpc_failover.py
sudo install -o bepusdt -g bepusdt -m 600 deploy/payment/rpc-proxy/config.example.json /etc/payment-rpc-failover/config.json
# 在私有配置文件中填写并验证实际节点、链和端口后继续。
sudo -u bepusdt python3 -B /opt/payment-rpc-failover/rpc_failover.py --config /etc/payment-rpc-failover/config.json --check-config
sudo install -o root -g root -m 644 deploy/payment/rpc-proxy/payment-rpc-failover.service.example /etc/systemd/system/payment-rpc-failover.service
sudo systemctl daemon-reload
sudo systemctl enable --now payment-rpc-failover.service
```

`--check-config` 不联网，仅校验配置。`/health` 返回就绪状态、节点名称/主机名、
链 ID 验证及退避状态，不含完整 URL 或凭据。HTTP 200 本身不代表所有链就绪，
应检查 JSON 中每条启用链的 `ready` 和节点错误状态。

## 启用与核验顺序

1. 先启动代理，检查 `systemctl status payment-rpc-failover.service` 与实际端口的
   `/health`；每条所需链必须 ready。再验证真实区块、批量区块、token 日志及已知
   receipt 的读取，确认备节点能承接故障。探测时不要打印私有配置或完整 RPC URL。
2. 按网关实际安装位置安装通过测试的候选二进制；不要修改或直接补写支付数据库。
   在网关支持的配置入口将相关 `rpc_endpoint_*` 指向
   `http://127.0.0.1:<实际端口>/<chain>`，保留其它链与支付业务配置。
3. 将 dependency 模板安装到
   `/etc/systemd/system/bepusdt.service.d/payment-rpc.conf`，执行 daemon-reload，
   再按现有运维流程重启网关。使用 `Wants`/`After`，不改成会连带停止网关的
   `Requires`；这些依赖只保证启动顺序，不代替 RPC 健康检查。
4. 检查两个服务 active、无异常重启，持续观察区块扫描和错误计数。
   在真实支付或合法历史回溯出现时核验原生签名回调成功、站点完成且账本唯一。
   单纯 HTTP 200、健康检查或隔离测试不能代替这一步，也不能证明所有历史订单已恢复。

## 修复范围与实际限制

已保存的 2026-12-03 历史核验表明，12:19（北京时间）最终补丁上线后，正式网关
自动补扫并完成一笔先前未识别支付的原生回调，账本未重复。这里不保存客户、订单或
链上交易标识。这是历史部署结果，不能当作当前线上健康状态。

此次处理了 Alchemy 容量限制时无备用节点、立即重试，以及外部时间回溯失败返回
`(0,0)` 后仍入队和提前消耗回溯标记的问题。网关现在拒绝无效回溯范围和残缺响应，
回溯失败可下一轮重试，区块失败增加 500ms 退避。代理提供链 ID 验证、有限尝试、
节点熔断、整链退避及超时/并发隔离；不接受交易发送等写方法。

历史恢复依赖可用的 PublicNode；当时 Alchemy 仍容量耗尽，没有购买或恢复其额度，
不能将两个配置节点描述为两家都健康。公共 RPC 仍可能限流或故障；时间到区块的
回溯查询仍依赖原 helper，未增加 RPC 时间二分备用。网关失败区块继续重试且可能
延迟处理；本补丁没有全面重写队列、回溯调度或确认算法。

## 回滚

保留已验证可用的 RPC 路径，并根据故障组件单独回滚。若代理有问题，先将网关切到
已确认健康的备用路径，再停止或替换代理；不要直接恢复到仍受限的 Alchemy 地址。
若网关二进制有问题，可恢复先前备份并只重启网关，但旧版本包含本次回溯/重试缺陷，
恢复后必须重新观察漏识别与扫描错误，不能假定旧版本健康。

本补丁不迁移数据库。回滚程序不要覆盖已接收真实支付后的数据库或人工调整余额；
历史备份用于审计与灾难恢复，不能用来撤销已经发生的支付。恢复服务配置时应一并
核对 dependency drop-in，daemon-reload 后检查服务与 RPC 健康状态。
