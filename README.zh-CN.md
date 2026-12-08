# Jev Model Router

[English](README.md) | 简体中文

面向 AI Agent 的轻量开源模型路由器。保留现有 OpenAI Chat Completions 或 Anthropic Messages 客户端，既可以显式指定模型，也可以使用 `auto` 为每个请求自动选模。

## 为什么选择 Jev

- **为 Agent 客户端提供一个入口。** 沿用熟悉的 OpenAI 和 Anthropic 客户端入口，由 Jev 在[兼容矩阵](docs/compatibility.md)范围内接入已配置的 OpenAI 兼容或原生 Anthropic 生成上游。
- **路由策略可读、可改。** 用自然语言描述各模型的强项、弱项、费用和速度，再调整共享路由提示词，不必在每个 Agent 中硬编码选模规则。
- **证据可以检查和复现。** 对照冻结的固定模型、Jev 与 Semantic Router 快照，查看费用、限制和离线复现脚本。

阅读英文说明：[Agent 模型路由如何工作](docs/agent-model-routing.md)，以及何时应按请求选模、何时固定模型更合适。

[最新正式版](https://github.com/zerone-agents/jev-model-router/releases/latest)以单个 Go 服务配合 SQLite 运行，支持文本与工具调用流式输出，并提供管理 CLI 和中英文控制台。本地 Laya、敏感会话锁定、ArbiterOS 与 PostgreSQL 仍属规划。

## 客户端与上游支持

| 客户端入口 | OpenAI 兼容上游 | 原生 Anthropic 上游 |
| --- | --- | --- |
| `/v1/chat/completions` | JSON / SSE | JSON / SSE，包含受支持的思考与工具续写 |
| `/v1/messages` | 经转换支持 JSON / SSE | JSON / SSE，原生保真 |

支持范围以[兼容矩阵](docs/compatibility.md)公布的字段组合为准，无法保留语义的转换明确失败。BigModel `glm-5.3` 和 `glm-5.3-flash` 通过本地 Router 完成了 12 个原始 Agent SDK 示例，见[兼容范围与验证方法](docs/compatibility.md)。该结果不代表所有 Anthropic 部署或原生签名历史均兼容。

## 测评结果

七种策略回放同一份 Qwen3.8-Max / Flash 答案库。成绩栏为通过题数和生成费用（元），不含路由开销。

| 策略 | 代码（128 题） | 非代码（96 题） | 决策中位延迟：4090 / 四核 CPU（ms） |
|---|---:|---:|---:|
| Jev Model Router (云端 Jev) | 91 · 7.5988 | 86 · 0.5026 | — |
| Semantic Router | 85 · 6.5021 | 85 · 0.3110 | — |
| Jev Model Router (Laya) | 88 · 6.1811 | 84 · 0.2764 | 31.0 / 225.4 |
| Jev Model Router (Decider 2B) | 88 · 6.4732 | 88 · 0.7316 | 29.6 / 2,172.1 |
| Jev Model Router (D3 nano) | 87 · 8.3495 | 85 · 0.3746 | 28.3 / 2,248.9 |
| 固定 Max | 88 · 8.7390 | 88 · 0.9874 | — |
| 固定 Flash | 85 · 0.9988 | 84 · 0.1811 | — |

本地延迟来自预热后的 8 题串行测试。分流次数、P95、不同题集上的历史云端延迟及复现方法见[完整报告](docs/benchmarks/local-routing-224.md)。

## 快速开始

推荐使用 [Docker Compose 快速开始](quickstart/README.zh-CN.md)：直接拉取预构建镜像、持久化 SQLite，并包含管理界面，无需本地安装 Go 或 Node。

### For Agent

通过你的 Skill 安装器安装本仓库的 [`skills/jev-router`](skills/jev-router/SKILL.md)：仓库地址为 `https://github.com/zerone-agents/jev-model-router`，目录为 `skills/jev-router`，技能名为 `jev-router`。也可以克隆仓库，再通过 Agent 的本地 Skill 加载机制注册该目录。请保留仓库副本，SKILL 会引用其中的部署和配置文档。

加载 `jev-router` 后，按 SKILL 中的步骤通过 Docker Compose 部署 Jev Model Router，配置供应商、模型与自动路由，并验证连通性。SKILL 包含部署步骤和 CLI 配置流程。

### 本地 CLI

通过 GitHub Releases 下载 CLI，即可管理远程 Compose 实例，详见 [CLI 安装与远程访问](docs/cli-installation.zh-CN.md)。

### 从源码运行

需要 Go 1.27.0；SQLite 驱动无需 CGO。

```sh
go build -o /tmp/jev-router ./cmd/jev-router
# 通过安全环境注入不同的 JEV_ROUTER_SETTINGS_TOKEN / JEV_ROUTER_INFERENCE_TOKEN
/tmp/jev-router serve
```

默认监听 `127.0.0.1:8080`，数据库为 `.data/router.sqlite`。支持 `serve --config conf.json` 和环境变量覆盖，详见[启动配置](docs/configuration.md)。启动时必须存在两种不同凭证。

如果 Jev 对你的 Agent 有帮助，欢迎 Star 仓库以关注后续版本，也让更多开发者发现它。

## 管理 UI

```sh
/tmp/jev-router serve
# 在另一个终端打开页面
/tmp/jev-router dashboard
# 无浏览器环境：仅输出地址，不探测或打开浏览器
/tmp/jev-router dashboard --no-open
```

UI 由同一个 Go 可执行文件提供，路径为 `/dashboard/`。远程实例使用 `dashboard --url https://router.example.com`。该命令不会自动启动服务或向浏览器传递凭证。页面输入 Settings 凭证后交换为 7 天 HttpOnly 会话，刷新与同凭证重启后保留登录，注销撤销当前会话。远程浏览器访问要求 HTTPS 并配置 `JEV_ROUTER_DASHBOARD_ORIGIN`；见[会话配置](docs/configuration.md#dashboard-sessions)。

中英文 UI 可查看实例状态、模型、路由提示词和路由记录，通过现有管理 API 修改模型描述及提示词，保留版本冲突和显式同键重试语义。供应商、模型映射与能力仍通过 CLI 配置。开发与能力边界见 [UI 说明](web/README.md)。

## Agent 配置流程

```sh
/tmp/jev-router --help
/tmp/jev-router schema
/tmp/jev-router schema providers.put
/tmp/jev-router call status.get --json /tmp/empty-object.json
/tmp/jev-router call providers.put --json /tmp/provider.json --expected-version 1 --idempotency-key setup-provider-1
```

`empty-object.json` 内容是 `{}`。供应商完整配置示例（先注入 `PROVIDER_API_KEY`）：

```json
{"id":"cloud","protocol":"openai","base_url":"https://api.openai.com/v1","secret_ref":"env:PROVIDER_API_KEY"}
```

按 `schema models.put` 配置禁用模型 → `call models.test --id <ID>` 固定连接测试 → 读取版本并启用 → `route.inspect` 检查。多候选 auto 还需 `decision.put` 配置 Jev 根地址、原生模型版本和密钥引用。用 `prompt.put` 修改唯一默认均衡模板。复杂输入使用 JSON 文件或 stdin，所有写入携带版本与幂等键。完整工作流见[配套 SKILL](skills/jev-router/SKILL.md)。

通过 `/v1/models` 查询已启用的对外模型 ID。settings 凭证仅用于管理及固定测试，生成请求使用 inference 凭证。

## 调用推理接口

OpenAI 客户端的 base URL 使用 `http://127.0.0.1:8080/v1`；Anthropic SDK 使用根地址 `http://127.0.0.1:8080`，SDK 会追加 `/v1/messages`。两者均使用 inference 凭证，模型填写 `auto` 或已启用的对外 ID。

```sh
curl http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer $JEV_ROUTER_INFERENCE_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"Hello"}],"max_tokens":1024}'

curl http://127.0.0.1:8080/v1/messages \
  -H "x-api-key: $JEV_ROUTER_INFERENCE_TOKEN" \
  -H 'anthropic-version: 2023-06-01' \
  -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"Hello"}],"max_tokens":1024}'
```

增加 `"stream":true` 可使用 SSE。Messages 可在已记录的字段与模型配置边界内选择 OpenAI 兼容或原生 Anthropic 上游。见 [Anthropic SDK 示例](examples/anthropic-messages.mjs)、[原生 Messages 兼容范围](docs/compatibility.md#native-messages-clients-with-native-anthropic-upstream-51)及[原生上游配置](docs/configuration.md#native-anthropic-generation-upstream)。

## 路由约定

- 零候选失败、单候选直达、多候选每次调用 Jev；显式选择跳过 Jev。
- 偏好尽量交给提示词和自然语言模型卡；代码仅锁定权限、能力、容量及协议边界。
- `auto` 为保留 ID。完整生成请求不裁剪，参数不静默丢失。SDK 重试保持禁用，显式请求绝不换模；Auto 在符合条件的生成失败且尚未产生语义输出时，最多重新选模一次。
- Jev 模式没有敏感路由保证；对话文本可能送往 Jev；图片数据、工具定义、参数和输出不发送，工具历史仅保留配对的 ID 与名称等关联记录。
- 配置写入立即影响新请求；禁用模型不撤销在途快照。
- 记录保存路由元数据，以及最后一条用户消息经提醒块过滤、空白归一化后最多 500 个 Unicode 字符的文本摘要；详见[摘要契约](contracts/README.md#routing-record-pagination-and-retention)。已有记录不会重写。默认保留 7 天且最多 10 万条，超限丢弃最旧记录，尽力写入并公开降级状态，不是审计日志。

支持字段及估算局限见[兼容矩阵](docs/compatibility.md)，真实质量与费用的验证方式见[评测说明](docs/evaluation.md)。

## 架构

```mermaid
flowchart TD
    Agent[Agent 模型客户端] --> API[Chat Completions / Messages JSON / SSE]
    Skill[配套 SKILL] --> CLI[Go CLI]
    CLI --> Admin[管理 HTTP / schema]
    Admin --> Management[共享管理服务]
    Management --> SQLite[SQLite 配置 / 版本 / 幂等 / 记录]
    Management -->|route.inspect| Planner[路由规划]
    API --> Planner
    SQLite -->|配置快照| Planner
    Planner -->|多候选 auto| Jev[Jev 原生 choice]
    Planner --> Executor[单目标执行]
    Executor --> Bifrost[Bifrost Core]
    Bifrost --> Models[OpenAI 兼容 / 原生 Anthropic 上游]
    API -->|尽力写入| SQLite
```

## 目录

```text
.
├── cmd/          # 可执行入口
├── internal/     # 路由、管理、存储与协议适配
├── contracts/    # 机器契约与校验
├── templates/    # 唯一均衡提示词
├── skills/       # Agent 工作流
├── tests/        # 黑盒端到端测试
├── evals/        # 显式付费评测工具与合成数据
├── services/     # 后续本地 Laya 服务
├── web/          # 嵌入式双语管理 UI
└── docs/         # 架构、配置、兼容及协作规范
```

## 开发验证

CI 并行运行测试与 lint。Lint 使用固定版本的 golangci-lint，启用 govet、staticcheck、unused，检查产品代码及本地修改的依赖文件是否符合 gofmt。未修改的 Bifrost 源码快照与上游保持逐字节一致，详见[依赖维护说明](third_party/bifrost/README.md)。

```sh
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
golangci-lint run ./...
# 应无输出；有输出时用 gofmt -w 修正对应文件
git ls-files -z '*.go' ':!:third_party/bifrost-core/**' | xargs -0 gofmt -l
gofmt -l third_party/bifrost-core/providers/utils/{utils,proxy_context,proxy_config_failure_test,proxy_tls_close_test,proxy_connect_test}.go
python3 scripts/verify-bifrost-snapshot.py
(cd third_party/bifrost-core && go test -race ./providers/utils -count=1)
go test ./... -count=1
go test -race ./... -count=1
go vet ./...
```

默认测试只访问本地模拟端点。可选 SDK 集成需要本地 SDK；显式启用的真实验收会调用付费上游并可能执行示例工具，见[验证范围](docs/compatibility.md#sdk-完整-agent-examples)。[架构](docs/architecture.md)、[管理契约](contracts/README.md)、[领域术语](CONTEXT.md) 是协作入口。本地研究、实施规格、ADR 与逐次验收记录按约定不进入 Git。
