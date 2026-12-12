# BEpusdt 外部收银台

本目录只修改 official 主题的付款界面。对应上游提交见 [../build.sh](../build.sh)，主题依照 [上游许可](../LICENSE.upstream) 提供。仓库不保存生产配置、订单、收款地址或上游静态资源副本。

## 构建

使用固定版本 BEpusdt 的干净源码和 Python 3.9+。从本目录执行以下命令。输出路径须为新目录，且不得位于上游目录内。

```sh
python3 render.py /path/to/BEpusdt/static/checkout /tmp/mint-release/checkout
python3 test_checkout.py /tmp/mint-release/checkout
```

构建器核验原模板和原支付脚本的 Git blob，保留网关提供的全部静态资源和其他主题。只替换 official/views/checkout.html 中的付款区域，加入 mint.css、stage.html 和 mint.js。原支付脚本继续负责订单、精确金额、二维码、支付方式、状态轮询、交易详情和返回链接。手动查询会重新打开当前 GET 收银台页面。状态冲突时优先呈现网关已经确认的成功结果。页面不负责余额入账。

离线测试使用 Python Playwright 1.48+、Chrome、NumPy 和 OpenCV。测试拦截所有网络请求，使用模拟订单解码二维码并验证按钮、状态转换、过期、延迟确认和原样返回链接。可追加 `--rendered /path/to/response.html` 验证网关实际渲染的无订单数据 HTML。请勿把真实订单和线上响应放进仓库。

## 发布与回滚

1. 检查正在运行的版本、原版前端资源摘要、网关和 RPC 代理健康状态以及未完成订单。对照[支付运维说明](../../README.md)在服务器私有目录备份服务文件、程序、配置及一致性数据库副本。
2. BEpusdt 启动时优先读取工作目录下的 `static/checkout`，不会将外部和内嵌主题合并。保留完整 checkout 目录，包括两个主题的 checkout.json、views、assets。检查服务账号的读取权限。若已有外部主题，先保存并核对差异。
3. 在无在途订单的时段原子切换目录并重启 BEpusdt。不要重启代理或更改签名、通知、站点配置。核验服务、代理、收银台的静态资源摘要及标记 `data-skin="mint-v1"`。复测订单接口时仅使用模拟传输。实际到账与记账唯一性须以真实订单的后续记录核对。
4. 回滚时恢复原外部主题目录。若原先只有内嵌主题，将新增的 checkout 目录移出查找路径，重启 BEpusdt 并核对旧版摘要。模板回滚时保留现有数据库，不使用备份覆盖新增交易。
