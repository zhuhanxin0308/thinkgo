# ThinkGo Framework

`github.com/zhuhanxin0308/thinkgo/v3` 是 ThinkGo 的公共 Go 模块，框架源码位于仓库根目录。业务项目通过 CLI 创建，拥有独立的模块、配置和应用目录。

[安装与创建项目](#安装与创建项目) · [原生多应用](#原生多应用) · [路由安全默认值](#路由安全默认值) · [性能对比](#性能对比) · [完整文档](docs/README.md)

## 安装与创建项目

需要 Go 1.27.4 或更新版本。该安全基线包含 [GO-2026-6859](https://pkg.go.dev/vuln/GO-2026-6859) 的 `net/http` 修复；已有二进制需要使用修复版本重新构建并部署。将 Go 的可执行文件安装目录加入 PATH：

```bash
go install github.com/zhuhanxin0308/thinkgo/v3/cmd/thinkgo@v3.0.6
thinkgo create my-project
cd my-project
go test ./...
thinkgo list
thinkgo build linux/amd64
```

`create` 在当前目录下生成指定项目目录，包含 HTTP 和 CLI 入口、默认 index 应用、配置 JSON、语言包、模板、静态资源及测试。目标必须不存在或为空；隐藏文件和子目录也会使创建被拒绝。进入项目后可用 `thinkgo run` 启动服务，或用 `thinkgo make:app admin` 添加应用。

`go get github.com/zhuhanxin0308/thinkgo/v3@v3.0.6` 用于已有 Go 项目添加依赖；安装 CLI 使用上面的 `go install`。下游项目直接依赖公开版本，不需要克隆框架或添加本地 `replace`。

`build` 将二进制、配置 JSON、语言包、模板和静态资源写入 `dist/<平台>`，再次构建同一平台会覆盖该平台产物。Linux 产物还包含 `Dockerfile` 和 `docker-compose.yml`，可进入产物目录执行 `docker compose up -d --build`。发布包不包含 `.env` 和运行数据，数据库、端口等部署配置应在部署环境核对。

完整用法见[安装](docs/基础/安装.md)、[命令行](docs/命令行/README.md)和[目录结构](docs/基础/目录结构.md)。

## 原生多应用

框架通过编译期 `ApplicationDefinition` 清单运行一个或多个相互隔离的应用。每个应用拥有独立配置叠加、容器、Provider、路由、中间件、运行目录和关闭生命周期；HTTP 宿主按域名、路径映射或显式绑定选择应用。所有已编译应用会在网络监听前完成初始化和路由冻结，任一应用失败都会阻断启动。

```go
package main

import framework "github.com/zhuhanxin0308/thinkgo/v3"

func registerGlobalComponents(*framework.App) error { return nil }
func registerIndexComponents(*framework.App) error  { return nil }
func registerAdminComponents(*framework.App) error  { return nil }

func main() {
    application := framework.NewAppUninitialized(".")
    defer func() {
        if err := application.Close(); err != nil {
            panic(err)
        }
    }()

    err := application.RegisterApplications(
        registerGlobalComponents,
        framework.ApplicationDefinition{Name: "index", Register: registerIndexComponents},
        framework.ApplicationDefinition{Name: "admin", Register: registerAdminComponents},
    )
    if err != nil {
        panic(err)
    }
}
```

业务项目通常由 `service:discover` 生成上述清单，不需要手工维护注册表。项目级 `app.default_app`、`app.app_map`、`app.domain_bind`、`app.deny_app_list` 和 `app.app_express` 决定请求解析；应用目录下的配置不能反向修改宿主监听地址或项目级解析规则。

## 路由安全默认值

ThinkGo 默认关闭自动路由、开启强制路由。`config/route.json` 中的 `url_route_must` 缺省为 `true`，新项目也显式采用该配置：

```json
{"url_route_must": true}
```

控制器注册不等于公开其所有动作；业务入口应按 HTTP 方法显式注册路由。未命中规则时不再按 URL 自动调用控制器动作，没有显式 MISS 等接管时返回 404。强制路由不等于 `route_complete_match`，也不替代认证、授权和 CSRF。

客户端的 `X-HTTP-Method-Override` 只对原始 POST 生效，且只接受单个 PUT、PATCH 或 DELETE。其他值和重复的头部会被忽略，`Request.Method(true)` 始终可读取原始方法。

已有项目显式配置的 `url_route_must=false` 或注册期调用 `EnableAutoRoute(true)` 仍是主动启用自动调度，不会被自动重写。采用安全默认策略时，应删除旧的显式 `false` 或改为 `true`，并核对路由加载器。完整行为与边界见[自动路由](docs/路由/自动路由.md)。本节描述当前源码策略，已发布版本以对应版本实现为准。

SPA 入口只回退 GET 和 HEAD 的非 API 请求，且请求路径末段必须没有扩展名。静态资源仍按文件提供，缺失资源返回 404。要让 `/release/3.0.8` 等带扩展名的业务路径返回页面，请显式注册对应路由。

## 浏览器会话安全

`Response.Content` 默认使用 `text/plain; charset=utf-8`，并保留显式指定的内容类型。返回可信的 HTML 页面时使用 `Response.HTML`，视图路由会自动发送 HTML 类型。

`browser_cookie` 应用默认启用 CSRF 和安全响应头；启用 Session 时也会推导这一 profile。认证成功后使用 `Session.SetAuthenticated` 轮换 ID，再处理持久化结果。生产或预发环境可显式设置 `app.security_strict=true`，检查 Cookie 属性和未知会话 ID 策略。升级时核对 CSRF 密钥、客户端令牌提交和 CSP 所需资源，完整配置见[严格安全检查](docs/security/strict-security.md)和[会话认证轮换](docs/security/session-identity.md)。

## 上传安全默认值

`PutFile` / `PutFileAs` 未提供 `upload_policy` 时默认拒绝保存；处理不可信文件应显式配置允许扩展与嗅探 MIME 的配对及实际字节上限。框架默认 `local` 磁盘在非 Web 的 `runtime/storage`，公开磁盘需显式选择。业务已经校验的可信输入可设置 `trusted_upload: true` 保留旧调用行为，此出口不做类型或大小验证。迁移方法与边界见[上传策略](docs/security/upload-policy.md)。

## 性能对比

### 2026-12-07：main 主干同机跨框架实测

本次测试固定于拉取并核对的 [`main@d29adc10`](https://github.com/zhuhanxin0308/thinkgo/commit/d29adc102648d0b9f2cd357a371c74337cf475a0)，完成 **8 个框架、9 种运行配置、5 个业务场景、2 种负载模型、每组 3 次重复，共 270 轮**。正式测量于北京时间 2026-12-07 00:29—04:02 连续运行，全部轮次通过数据库一致性审计；有效慢轮和错误轮均保留。

ThinkGo 使用主干源码及原生应用生命周期。测量二进制来自清洁提交 `9d277860`，相对上述主干的源码增量仅为资源采样器及其测试：用内核启动计数和 `CLOCK_BOOTTIME` 识别进程及 CPU 计量边界，修复 WSL 校时触发的 PID 复用误判。完整源码树、编译参数、依赖及二进制摘要见[构建与环境清单](docs/benchmarks/2026-12-07-main/raw/manifest.json)。

[实验协议](docs/benchmarks/2026-12-07-main/raw/contracts/protocol.json) · [270 轮原始证据](docs/benchmarks/2026-12-07-main/raw/index.json) · [逐轮 CSV](docs/benchmarks/2026-12-07-main/charts/rounds.csv) · [汇总 CSV](docs/benchmarks/2026-12-07-main/charts/summary.csv) · [全部图表](docs/benchmarks/2026-12-07-main/charts/)

**闭环成功吞吐。** 固定 64 并发，每轮预热 10 秒、测量 30 秒，下表为三次重复的**窗口内成功请求/秒中位数**。目录、详情、事务下单、工单评论和混合业务均经过真实 HTTP、PostgreSQL 与 Redis；各实现使用共同 SQL 和业务合同。混合比例为 40% 目录、30% 详情、20% 下单、10% 工单，详情采用 90% 热键访问轨迹。

| 配置（版本） | 商品目录 RPS | 商品详情 RPS | 事务下单 RPS | 工单评论 RPS | 混合业务 RPS |
|---|---:|---:|---:|---:|---:|
| **ThinkGo main@d29adc10** | **3,255.0** | **5,728.3** | **758.8** | **1,231.1** | **2,033.5** |
| Gin 1.12.0 | 3,284.4 | 6,805.6 | 748.2 | 1,772.6 | 2,240.2 |
| Echo 5.4.4 | 3,497.9 | 7,583.8 | 547.0 | 1,603.5 | 2,005.6 |
| Fiber 3.6.1 | 4,430.1 | 5,323.3 | 683.1 | 1,269.3 | 1,568.6 |
| Beego 2.3.10 | 3,168.6 | 5,298.3 | 492.0 | 996.7 | 1,676.3 |
| Iris 12.2.11 | 3,013.5 | 6,866.9 | 479.1 | 1,567.7 | 1,686.2 |
| ThinkPHP 8.1.4 / FPM | 1,736.7 | 1,788.4 | 698.6 | 1,114.7 | 1,130.9 |
| Laravel 13.40.0 / FPM | 765.1 | 816.2 | 256.8 | 496.6 | 609.8 |
| Laravel 13.40.0 / Octane | 898.5 | 935.4 | 438.7 | 705.1 | 710.9 |

![主干与其他框架五个业务场景的成功吞吐，中位数及三轮完整范围](docs/benchmarks/2026-12-07-main/charts/closed_throughput.png)

ThinkGo 混合业务三轮为 **1,441.6–2,155.8 RPS**，中位数比 Gin 低 **9.2%**，两者观察范围重叠。ThinkGo 下单中位数在本批 Go 配置中最高，详情吞吐则低于 Echo 的全部三轮观察值。各场景高低不同，三个样本及其范围不足以形成稳定的整体排名，也不与下方不同机器的历史数据计算版本收益。

**共同开放到达率下的尾延迟。** 目录、详情、下单、工单、混合分别固定为 **382、408、128、248、304 请求/秒**，每个场景对所有配置采用同一个绝对到达率，最多 256 个在途请求。下表为三轮 P99 中位数，单位 **ms**；延迟从计划到达时刻计算，包含调度等待，未发出的丢弃请求单独计数。

| 配置 | 商品目录 P99 | 商品详情 P99 | 事务下单 P99 | 工单评论 P99 | 混合业务 P99 |
|---|---:|---:|---:|---:|---:|
| ThinkGo | 3.337 | 4.803 | 3,426.303 | 2,953.215 | 2,615.295 |
| Gin | 4.987 | 4.615 | 3,158.015 | 2,842.623 | 2,521.087 |
| Echo | 3.873 | 4.623 | 3,158.015 | 2,918.399 | 2,656.255 |
| Fiber | 3.803 | 4.583 | 3,663.871 | 2,818.047 | 2,623.487 |
| Beego | 3.771 | 5.315 | 2,879.487 | 2,983.935 | 2,668.543 |
| Iris | 5.635 | 4.963 | 3,074.047 | 2,775.039 | 3,125.247 |
| ThinkPHP-FPM | 4.391 | 11.647 | 2,818.047 | 2,887.679 | 2,715.647 |
| Laravel-FPM | 22.735 | 15.063 | 2,807.807 | 2,906.111 | 2,834.431 |
| Laravel-Octane | 6.583 | 7.399 | 2,779.135 | 2,820.095 | 2,736.127 |

![共同开放负载下的 P99 中位数与完整三轮范围，保留秒级长尾](docs/benchmarks/2026-12-07-main/charts/open_p99.png)

读取场景与写入场景的延迟差异很大。写入和混合场景在本机整条调用链中出现秒级长尾及调度丢弃，应结合错误计数阅读，不能只按吞吐或 P99 的细小名次判断框架优劣。

**混合业务的资源成本。** 下表为三轮中位数，范围见[汇总 JSON](docs/benchmarks/2026-12-07-main/charts/summary.json)。CPU 包含应用及 Nginx 进程树，以本轮成功请求数为分母，含排空阶段；PSS 是进程树的采样峰值。

| 配置 | 闭环 CPU ms/成功请求 | 开放 CPU ms/成功请求 | 闭环 PSS MiB | 开放 PSS MiB |
|---|---:|---:|---:|---:|
| ThinkGo | 0.732 | 1.129 | 38.2 | 46.8 |
| Gin | 0.647 | 1.056 | 35.4 | 44.0 |
| Echo | 0.636 | 1.022 | 25.2 | 33.6 |
| Fiber | 0.841 | 0.986 | 28.7 | 36.7 |
| Beego | 0.837 | 1.056 | 32.6 | 43.4 |
| Iris | 0.822 | 1.018 | 40.3 | 48.6 |
| ThinkPHP-FPM | 1.946 | 1.174 | 56.2 | 58.1 |
| Laravel-FPM | 3.931 | 3.285 | 85.4 | 87.3 |
| Laravel-Octane | 3.436 | 2.387 | 1,170.3 | 1,175.3 |

[闭环 CPU 图](docs/benchmarks/2026-12-07-main/charts/cpu_closed.png) · [开放 CPU 图](docs/benchmarks/2026-12-07-main/charts/cpu_open.png) · [闭环 PSS 图](docs/benchmarks/2026-12-07-main/charts/memory_closed.png) · [开放 PSS 图](docs/benchmarks/2026-12-07-main/charts/memory_open.png)

全部 270 轮内存采样完整。另有 **3 轮 CPU 观测不完整**：Laravel-FPM 闭环详情第 1 轮、闭环下单第 2 轮，以及 Laravel-Octane 闭环下单第 1 轮出现已观察进程消失；对应三组 CPU 汇总标为 N/A，不用零值或剩余两轮替代。

**错误与一致性。** 正式测量共成功完成 **9,819,212** 次请求；下表完整保留各类失败、丢弃和未确认提交。

| 指标 | 闭环 135 轮 | 开放 135 轮 |
|---|---:|---:|
| 计划请求 | 8,667,181 | 1,190,700 |
| 成功完成（含排空） | 8,666,649 | 1,152,563 |
| 窗口内成功完成 | 8,658,045 | 1,152,393 |
| HTTP 状态错误 | 29 | 2 |
| 传输错误 | 503 | 1,060 |
| 语义错误 | 0 | 0 |
| 调度丢弃 | 0 | 37,075 |
| 未确认订单提交 | 198 | 106 |
| 未确认评论提交 | 43 | 0 |

共 **90 轮**存在未成功请求。例如 [ThinkGo 开放下单第 2 轮](docs/benchmarks/2026-12-07-main/raw/rounds/open-order-thinkgo-2/round.json)的 3,840 个计划请求中，1,923 个未成功：1,155 个调度丢弃、767 个传输错误、1 个 HTTP 状态错误，该轮另有 [40 个未确认订单提交](docs/benchmarks/2026-12-07-main/raw/rounds/open-order-thinkgo-2/audit.json)。审计通过表示金额、库存、租户归属等数据库不变量成立，仍需分别考虑请求失败和客户端未确认的提交。

[闭环错误图](docs/benchmarks/2026-12-07-main/charts/errors_closed.png) · [开放错误图](docs/benchmarks/2026-12-07-main/charts/errors_open.png) · [缓存观测图](docs/benchmarks/2026-12-07-main/charts/cache_open.png)

**条件与复现。** 本机为 Windows 上的 WSL2 / Linux x86_64，AMD Ryzen 5 7500F，12 个可见逻辑 CPU，WSL 可见约 15.4 GiB 内存；应用及 Nginx 绑定逻辑 CPU 0–2，资源非独占。PostgreSQL 数据位于 Samsung 990 PRO NVMe 上的 ext4 回环盘。固定使用 Go 1.27.4、PHP 8.5.12、PostgreSQL 18.6、Redis 8.10.3、Nginx 1.30.6；Laravel 常驻模式为 Octane 2.23.0 / RoadRunner 3.0.1，PHP 配置采用 24 个 worker。连接预算、CPU 亲和性、数据集与查询计划均随[原始证据](docs/benchmarks/2026-12-07-main/raw/)归档。本结果适用于该机器和业务协议，包含框架请求生命周期、驱动及依赖服务成本；各框架 ORM 和生产容量需另行验证。

使用[运行入口](benchmarks/business/tools/run.py)的 `measure` 模式与本批归档协议复现，输出到新目录；[渲染入口](benchmarks/business/tools/render.py)会校验完整矩阵、文件摘要和业务审计后生成图表。Go 业务模块测试及 Python 工具测试套件通过（205 项，2 项跳过）；采样器有 19 项针对性测试，[语句覆盖率 92.2%、分支覆盖率 92.7%](docs/benchmarks/2026-12-07-main/validation/resources-coverage.json)。

**准备阶段单独归档。** [原采样器的 10 轮尝试](docs/benchmarks/2026-12-07-main/attempts/before-clock-fix/)因 WSL 校时暴露采样缺陷；[修复后的机械盘尝试](docs/benchmarks/2026-12-07-main/attempts/hdd/)完成 54 轮后，同一订单预热两次出现 4、12 个失败请求，[数据库日志](docs/benchmarks/2026-12-07-main/attempts/hdd/postgres-console.txt)记录到较长刷盘耗时。切换 NVMe 后，先执行 [5 轮预检](docs/benchmarks/2026-12-07-main/validation/pilot-ssd/)，再独立完成本批 270 轮。上述准备数据均保留，未混入正式汇总；本批 NVMe 正式矩阵没有中断或替换已完成轮次。

### 2026-11-08：日志关闭修复前后同机比较

该历史批次完成 **300 个完整审计轮次**：8 个框架、10 种配置、5 个业务场景、闭环与开放两种负载、每组 3 次重复。十种配置包含 ThinkGo 日志关闭修复前和修复后两组，使用相同业务源码、SQL、数据和主机条件。

两组 ThinkGo 都配置 `log.close=true`、空日志通道。修复解决了旧版关闭输出后仍准备字段、脱敏、序列化和入队的问题；其他配置也关闭普通访问日志，但错误日志策略不同。具体修复范围、各框架设置和 Octane 最终有效日志级别见报告的[日志关闭口径](docs/benchmarks/2026-11-08-log-close/REPORT.md#日志关闭口径)。

[本批完整报告与复现](docs/benchmarks/2026-11-08-log-close/REPORT.md) · [原始证据](docs/benchmarks/2026-11-08-log-close/raw/) · [逐轮 CSV](docs/benchmarks/2026-11-08-log-close/charts/rounds.csv) · [汇总 CSV](docs/benchmarks/2026-11-08-log-close/charts/summary.csv)

下表为 **64 并发、30 秒窗口、三次重复的窗口内成功请求/秒中位数**；变化只使用本批修复前后数据计算。

| 场景 | ThinkGo 修复前 RPS | ThinkGo 修复后 RPS | 中位数变化 |
|---|---:|---:|---:|
| 商品目录 | 6,305.400 | 7,127.100 | +13.03% |
| 商品详情 | 10,177.233 | 11,987.233 | +17.78% |
| 事务下单 | 1,313.667 | 1,420.700 | +8.15% |
| 工单评论 | 3,352.467 | 3,235.300 | −3.49% |
| 混合业务 | 3,620.333 | 3,533.567 | −2.40% |

![2026-11-08 十配置的闭环吞吐中位数及完整三轮范围](docs/benchmarks/2026-11-08-log-close/charts/closed_throughput.png)

五个场景的应用与 Nginx CPU 成本中位数降低 **3.29%–16.49%**，但吞吐和开放 P99 没有全面改善。修复后 ThinkGo 的目录、详情和混合吞吐中位数仍低于本批其他五种 Go 框架配置。报告保留全部观察范围；三个重复不构成统计显著性或稳定排名。

300 个完整轮次累计成功 **22,065,202** 次，另有 **21 次 HTTP 状态错误、241 次传输错误、14,593 次调度丢弃和 5 条未确认评论提交**，涉及的 6 个异常轮全部保留。恢复归档还包含 **1 次控制器超时、审计与资源证据未收齐的 Beego 工单正式测量尝试**，以及 **5 次测量前未完成尝试**，均在报告中单独披露，不混入三轮汇总。21 轮应用内存和 1 轮应用 CPU 观测不完整，对应组标为 N/A。

本批主机为 Intel Xeon Platinum 8573C，可见 9 个逻辑 CPU，非独占资源。它与下面历史批次的主机不同，不能把跨批数值直接拼接为版本收益。

### 2026-11-07：历史通用业务实测

**2026-11-07 通用业务实测**比较 ThinkGo **v3.0.3**、ThinkPHP、Laravel、Gin、Echo、Fiber、Beego 和 Iris。Laravel 分别采用 PHP-FPM 与 Octane / RoadRunner，共九种运行配置。各实现通过真实 HTTP、PostgreSQL 和 Redis 执行共同业务合同与 SQL；框架、运行时及依赖版本均已锁定。

[完整实测报告与复现步骤](docs/benchmarks/2026-11-07/REPORT.md) · [业务与压测源码](benchmarks/business/) · [原始轮次证据](docs/benchmarks/2026-11-07/raw/) · [测试与覆盖率证据](docs/benchmarks/2026-11-07/validation/test-summary.json)

已完成 **270 轮**正式测量，成功处理 **32,516,790 次已发请求**，另保留 **4 次计划请求的调度丢弃**。270 轮事务审计全部通过，HTTP 状态、传输、语义错误和未确认提交均为零。报告包含 10 组 SVG/PNG 图、逐轮及汇总 CSV，并披露预热中断、恢复与资源采样边界。

下面是固定 **64 并发**、每轮 **30 秒**、三次重复的**窗口内成功请求/秒中位数**。目录为分类首屏读取，详情采用 90% 热键访问轨迹，订单为新建两商品事务，工单为带权限与版本更新的评论写入；混合比例为 40% 目录、30% 详情、20% 下单、10% 工单。完整报告同时保留三轮最小—最大范围，不以这些中位数形成跨业务综合分数。

| 配置 | 商品目录 RPS | 商品详情 RPS | 事务下单 RPS | 工单评论 RPS | 混合业务 RPS |
|---|---:|---:|---:|---:|---:|
| ThinkGo | 11,483.5 | 15,254.9 | 2,575.4 | 5,839.1 | 6,222.6 |
| Gin | 14,389.3 | 23,149.7 | 2,526.4 | 6,382.3 | 6,679.1 |
| Echo | 14,350.8 | 23,291.3 | 2,634.4 | 6,458.4 | 6,764.0 |
| Fiber | 15,044.7 | 25,843.4 | 2,573.1 | 5,395.7 | 7,580.1 |
| Beego | 13,806.4 | 21,117.7 | 2,219.6 | 6,416.4 | 6,920.8 |
| Iris | 14,487.4 | 23,468.9 | 2,561.9 | 6,527.6 | 7,104.6 |
| ThinkPHP-FPM | 4,462.6 | 4,521.7 | 2,139.2 | 3,382.4 | 3,846.3 |
| Laravel-FPM | 1,443.6 | 1,491.4 | 1,142.0 | 1,308.3 | 1,361.6 |
| Laravel-Octane | 1,867.1 | 1,929.6 | 1,282.8 | 1,616.0 | 1,596.2 |

![五个业务场景的闭环成功吞吐及三轮范围](docs/benchmarks/2026-11-07/charts/closed_throughput.png)

ThinkGo 的目录、详情和混合吞吐中位数低于本次其他五个 Go 配置；订单中位数与多个 Go 配置接近且观察范围重叠。不同场景存在明显波动，应结合完整范围、共同开放负载下的尾延迟、错误和资源成本判断，不能将微小名次差解释为稳定优势。

共同开放到达率下，ThinkGo 的目录、详情、下单、工单和混合 P99 中位数分别为 **2.389、3.925、6.087、4.659、4.251 ms**。目录与混合的中位数在 Go 组较低，但相关观察范围重叠；详情与工单的中位数在 Go 组最高。混合业务应用与 Nginx 的 CPU 成本则在 Go 组最高，闭环为 **0.303 ms/成功请求**，开放为 **0.556 ms/成功请求**。本次结果不支持把 ThinkGo 描述为整体性能领先。

![共同开放到达率下的 P99，对数时间轴保留全部慢轮范围](docs/benchmarks/2026-11-07/charts/open_p99.png)

本次环境为 Linux / AMD EPYC 9V74，可见 9 个逻辑 CPU。应用与 Nginx 绑定 CPU 0–2，数据库、负载端和 Redis 另行绑定；亲和性不代表独占核或硬配额。初始业务表与索引约 148.78 MiB，PostgreSQL 缓冲区为 512 MiB；请求走本地 HTTP/1.1 长连接。运行模式、缓存、持久性、资源采样和结果边界见完整报告。

**历史快照单独保留：** [2026-09-24—25 数值表](docs/benchmarks/2026-09-24/RESULTS.md)、[历史测试条件](docs/benchmarks/2026-09-24/METHODOLOGY.md)、[历史来源及图表状态](docs/benchmarks/2026-09-24/SOURCE.md)。该快照对应 ThinkGo v3.0.2 与另一套硬件、业务及 PHP 部署条件，不能与本次数字直接拼接为版本提升比例。

## 发布与安全

v3 使用根标签 `v3.X.Y`，模块路径以 `/v3` 结尾。原有 v1、v2 标签保留；升级时需要同步修改依赖和 import 路径。发布工作流执行双 CGO 测试、Race Detector、逐包 80% 覆盖率、路由 fuzz、真实性能预算、MySQL/PostgreSQL/Redis/MongoDB/Neo4j 真实服务契约、静态与漏洞扫描，并生成 CycloneDX SBOM、SHA-256 校验和和构建 provenance。发布结果以 [GitHub Releases](https://github.com/zhuhanxin0308/thinkgo/releases) 和对应工作流状态为准，维护者流程见 [RELEASING.md](RELEASING.md)。

框架采用 Apache License 2.0，完整条款见本目录的 `LICENSE`。
