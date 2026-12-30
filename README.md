# ThinkGo Framework

`github.com/zhuhanxin0308/thinkgo/v3` 是 ThinkGo 的公共 Go 模块，框架源码位于仓库根目录。业务项目通过 CLI 创建，拥有独立的模块、配置和应用目录。

[安装与创建项目](#安装与创建项目) · [原生多应用](#原生多应用) · [路由安全默认值](#路由安全默认值) · [性能对比](#性能对比) · [完整文档](docs/README.md)

## 安装与创建项目

当前主分支需要 Go 1.27.5 或更新版本。将 Go 的可执行文件安装目录加入 PATH。升级已有项目时，请同时更新 CLI 与模块依赖，再执行 `thinkgo service:discover` 并重新构建。

```bash
go install github.com/zhuhanxin0308/thinkgo/v3/cmd/thinkgo@v3.2.0
thinkgo create my-project
cd my-project
go test ./...
thinkgo list
thinkgo build linux/amd64
```

`create` 在当前目录下生成指定项目目录，包含 HTTP 和 CLI 入口、默认 index 应用、配置 JSON、语言包、模板、静态资源及测试。目标必须不存在或为空；隐藏文件和子目录也会使创建被拒绝。进入项目后可用 `thinkgo run` 启动服务，或用 `thinkgo make:app admin` 添加应用。

`go get github.com/zhuhanxin0308/thinkgo/v3@v3.2.0` 用于已有 Go 项目更新依赖。下游项目直接依赖公开版本，无需克隆框架或添加本地 `replace`。

从 v3.2.0 起，`thinkgo run` 会托管项目声明的后台组件。已有独立进程管理器的项目使用 `thinkgo run --http-only`，避免同一角色重复启动。组件目录、停领与升级条件见[启动服务](docs/命令行/启动服务.md)。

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

2026 年 12 月 7 日，9 种配置在同一台机器上通过 HTTP、PostgreSQL 和 Redis 跑了 5 个业务场景。ThinkGo 使用当时的[主干代码](https://github.com/zhuhanxin0308/thinkgo/commit/d29adc102648d0b9f2cd357a371c74337cf475a0)。图中取三轮中位数，横条长度只在同一列内比较。

![64 并发下的成功吞吐，ThinkGo 混合业务每秒完成 2,033.5 次请求](docs/assets/throughput.svg)

![固定到达率下的 P99，ThinkGo 商品详情为 4.803 毫秒，混合业务为 2,615.295 毫秒](docs/assets/latency.svg)

![混合业务的 CPU 耗时和内存峰值，ThinkGo 闭环每次成功请求消耗 0.732 毫秒 CPU，峰值 PSS 为 38.2 MiB](docs/assets/resources.svg)

270 轮中有 90 轮出现请求失败或调度丢弃。写入和混合场景的 P99 达到秒级，结果仅适用于本次测试环境。[测试条件与原始数据](https://github.com/zhuhanxin0308/thinkgo/blob/v3.1.0/README.md#性能对比) · [复现方法](docs/基础/性能基准.md)

## 发布与安全

v3 使用根标签 `v3.X.Y`，模块路径以 `/v3` 结尾。原有 v1、v2 标签保留；升级时需要同步修改依赖和 import 路径。发布工作流执行双 CGO 测试、Race Detector、逐包 80% 覆盖率、路由 fuzz、真实性能预算、MySQL/PostgreSQL/Redis/MongoDB/Neo4j 真实服务契约、静态与漏洞扫描，并生成 CycloneDX SBOM、SHA-256 校验和和构建 provenance。发布结果以 [GitHub Releases](https://github.com/zhuhanxin0308/thinkgo/releases) 和对应工作流状态为准，维护者流程见 [RELEASING.md](RELEASING.md)。

框架采用 Apache License 2.0，完整条款见本目录的 `LICENSE`。
