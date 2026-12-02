# 快速开始

[English](README.md) | 简体中文

通过 Docker Compose 部署 Jev Model Router。单个容器提供 API 和管理 UI，命名卷持久化 SQLite。需要 Docker（含 Compose）和 Git。

## 启动（推荐）

默认从 Docker Hub 拉取 `zeroneai/jev-model-router:latest`，无需安装 Go、Node 或本地编译。要固定本文对应版本，在 `.env` 设置 `ROUTER_IMAGE=zeroneai/jev-model-router:0.1.28`。

```sh
git clone https://github.com/zerone-agents/jev-model-router.git
cd jev-model-router/quickstart
cp .env.example .env
```

编辑 `.env`：分别运行三次 `openssl rand -hex 32`，设置不同的 `JEV_ROUTER_SETTINGS_TOKEN`、`JEV_ROUTER_INFERENCE_TOKEN` 和 `JEV_ROUTER_ENCRYPTION_KEY`。前两项用于客户端认证，第三项用于加密托管模型凭证，必须与 SQLite 分开备份。执行 `chmod 600 .env`。该文件已被 Git 和镜像构建忽略，请妥善保管。生成与决策模型的 API Key 推荐启动后通过 CLI/API 配置，不再默认填入 `.env`。
```sh
docker compose up -d
docker compose ps
```

打开 http://127.0.0.1:8080/dashboard/ 并输入 settings 凭证。推理 API base URL 为 `http://127.0.0.1:8080/v1`，客户端使用 inference 凭证。通过 `ROUTER_PORT` 修改宿主机端口；`ROUTER_IMAGE` 接受包含版本标签或 digest 的完整镜像名。

默认仅绑定本机。远程访问需要配置 HTTPS 反向代理并明确调整网络绑定；非 loopback 地址的管理 UI 要求 HTTPS。

## 远程管理 API Key

先分别查询 `jev-router schema providers.put` 和 `jev-router schema decision.put`，确认均支持只写的 `api_key`。旧发布镜像可能仅支持供应商密钥托管；若 `decision.put` 尚无此字段，请升级到包含该功能的版本，或使用下方源码构建方式。不要假定 `latest` 已包含尚未发布的改动。

启动时配置加密主密钥后，通过私有 JSON 文件或 stdin 添加、轮换生成与决策 API Key，`api_key` 和 `secret_ref` 二选一。后续托管密钥变更无需修改 Compose 或重启。现有 `env:`/`file:` 引用继续支持；Compose 保留可选 `PROVIDER_API_KEY` 和 `TYPESAFE_API_KEY` 映射，仅用于兼容旧部署。更多外部环境变量须同时写入 `.env` 并显式映射到 Compose；已有引用迁移完成前请保留其变量。

默认请用户自行在命令行配置密钥。只有用户明确确认环境安全、无泄漏风险，并明确将 API Key 提供给 Agent 用于配置时，Agent 才协助操作。不要提交密钥或分享含密钥的 Compose 渲染结果；加密主密钥应单独备份，丢失后无法恢复托管密钥。
详见[远程 CLI 操作](../docs/cli-installation.zh-CN.md#托管供应商密钥)与[加密及恢复说明](../docs/configuration.md#managed-provider-credentials)。远程提交密钥要求 HTTPS，也可经 SSH 隧道使用回环 HTTP。反向代理终止 TLS 后应通过私有网络转发至容器。接口不返回明文密钥。旧密文版本会保留供在途请求使用；删除供应商不会清除历史密文及备份。尚未实现主密钥轮换，直接改值会导致存在托管记录的实例启动失败。

## 配置模型

初始数据库没有供应商和模型。容器健康检查仅确认管理 API 可访问，不代表上游健康或路由已就绪。

```sh
docker compose exec -T router jev-router schema
docker compose exec -T router jev-router schema providers.put
docker compose exec -T router jev-router schema decision.put
docker compose exec -T router jev-router call status.get --json - <<'JSON'
{}
JSON
```

每次写入使用读取到的当前版本。供应商输入示例：

```json
{"id":"cloud","base_url":"https://api.openai.com/v1","api_key":"YOUR_PROVIDER_API_KEY"}
```

请自行在终端创建私有 `provider.json`（例如先执行 `umask 077`），在本地替换示例占位值，再通过 stdin 传入。真实密钥不要放进命令参数、Shell 历史或聊天中；将 `VERSION` 替换为当前配置版本：

```sh
docker compose exec -T router jev-router call providers.put \
  --json - --expected-version VERSION --idempotency-key setup-provider-1 < provider.json
```

按[配套 SKILL](../skills/jev-router/SKILL.md)创建禁用模型、测试并启用。多候选 `auto` 还需配置 `decision.put`。先发现 schema，再创建私有 `decision.json`，包含 `base_url`、`model` 和只写的 `api_key`；第三方 Jev 兼容服务按文档填写 `path`。官网使用 `https://api.typesafe.ai` 和 `jev-1.13.0`。重新读取版本后，用 `docker compose exec -T router jev-router call decision.put --json - --expected-version VERSION --idempotency-key setup-decision-1 < decision.json` 提交。确认成功后删除本地凭证文件。配置仍通过共享管理 API 保存；`.env` 不会创建模型资源。连接测试和路由检查可能调用付费服务。

容器中的 `localhost` 指容器自身，上游应使用可达的主机名，不能直接照搬宿主机 loopback 地址。修改环境密钥后执行 `docker compose up -d` 重建服务。

## 从源码构建

```sh
docker compose -f docker-compose.yml -f docker-compose.build.yml up -d --build
```

从仓库根目录构建前端和 Go 程序，使用 `jev-model-router:local`，不覆盖发布镜像的标签。

## 运维

```sh
docker compose logs -f router
docker compose pull                 # 拉取发布镜像
docker compose up -d                # 使用新镜像重建，保留数据
docker compose down                 # 停止，保留 SQLite 卷
```

`docker compose down -v` 会删除数据库卷，包括配置和记录。升级前应停止服务并备份卷；不要让多个实例共享同一 SQLite 卷。文件密钥引用和其他参数见[启动配置](../docs/configuration.md)。

## 镜像发布（维护者）

Release 工作流构建 Linux amd64/arm64 镜像。必填 Actions Variable `DOCKERHUB_IMAGE` 设为 `zeroneai/jev-model-router`（namespace/repository，不带 registry host 或标签）。需配置具有 `zeroneai/jev-model-router` 推送权限的仓库 secrets：`DOCKERHUB_USERNAME` 和 `DOCKERHUB_TOKEN`。推送 `v*` 版本标签会发布版本镜像，正式版本同时更新 `latest`；手动触发会从所选 ref 发布 `latest`。PR 仅运行本地容器冒烟测试，跳过镜像发布任务。首次发布需要配置凭证并明确执行发布操作，添加工作流本身不会发布镜像。

## 华为云 SWR 镜像

Docker Hub 访问困难时，在 `.env` 中将 `ROUTER_IMAGE` 改为已发布的 SWR 镜像，再运行 `docker compose pull && docker compose up -d`。目标示例（实际可用性取决于维护者配置的地址和首次发布）：

```dotenv
ROUTER_IMAGE=swr.cn-east-3.myhuaweicloud.com/zerone/jev-model-router:latest
```

维护者沿用 Agent Hub 的仓库变量及 secret 名称：

| 类型 | 名称 | 值 |
| --- | --- | --- |
| Variable | `DOCKERHUB_IMAGE` | Docker Hub namespace/repository，如 `zeroneai/jev-model-router` |
| Variable | `REGISTRY_HOST` | SWR 域名，如 `swr.cn-east-3.myhuaweicloud.com` |
| Variable | `REGISTRY_IMAGE` | 不带标签的完整镜像路径，如 `swr.cn-east-3.myhuaweicloud.com/zerone/jev-model-router` |
| Secret | `DOCKER_REGISTRY_USER` | SWR 登录用户名 |
| Secret | `DOCKER_REGISTRY_PASSWORD` | SWR 登录密码 |

配置完整后，Release 将同一次构建及相同版本/latest 标签推送到 Docker Hub 和 SWR。两项 SWR 变量均未配置时只发布 Docker Hub；配置不完整或地址不匹配会报错。任一仓库认证或推送失败都会导致发布失败，宣布可用前需核实两个仓库。PR 构建不登录、不发布。私有 SWR 仓库要求用户认证；无需登录的 Quickstart 应使用公开镜像。

### Dashboard 会话

远程管理页面需在 `.env` 配置 `JEV_ROUTER_DASHBOARD_ORIGIN=https://router.example.com` 并重建容器。反向代理负责 TLS、保留原始 Host，后端保持私网访问。未配置 Origin 时，浏览器登录仅允许回环 HTTP。登录有效期固定为 7 天，刷新和同凭证重启后保留；注销撤销当前请求会话。CLI 仍使用 Bearer。容量、凭证轮换及备份恢复见[会话部署说明](../docs/configuration.md#dashboard-sessions)。

## 推理协议

OpenAI 客户端使用 Router `/v1` base URL；Anthropic SDK 使用 Router 根地址。`/v1/chat/completions` 与 `/v1/messages` 均可在各自兼容边界内接入 OpenAI 兼容与原生 Anthropic 上游。见[调用示例](../README.zh-CN.md#调用推理接口)、[原生 Messages 兼容范围](../docs/compatibility.md#native-messages-clients-with-native-anthropic-upstream-51)和[原生 Anthropic/BigModel 配置](../docs/configuration.md#native-anthropic-generation-upstream)。

## 可选：本地 Laya 决策

独立 Laya 服务可在本地选择模型与推理强度。这不代表生成也在本地，且本期不提供敏感会话锁定。Laya 加载或不可用时，Router 的管理接口和显式模型请求仍可使用。

在私有 `.env` 中增加独立随机值 `DECISION_API_KEY`，不要复用 Settings 或 inference 凭证。可选 Compose 配置会把它传给两个服务，不向宿主机开放 Laya 端口。

预构建镜像计划使用 `zeroneai/jev-model-router-laya`，首次发布尚未完成。当前请从仓库构建：

```sh
docker compose -f docker-compose.yml -f docker-compose.laya.yml -f docker-compose.laya.build.yml build laya
docker compose -f docker-compose.yml -f docker-compose.laya.yml -f docker-compose.laya.build.yml run --rm laya-provision
docker compose -f docker-compose.yml -f docker-compose.laya.yml -f docker-compose.laya.build.yml up -d router laya
```

镜像发布后，将 `LAYA_IMAGE` 设置为发布标签并省略构建覆盖文件。预置命令显式下载并校验固定版本权重；服务启动只读加载已验证卷，不自动下载。

通过 CLI 发现 `decision.put`，使用当前配置版本和幂等键，将 `base_url` 设置为 `http://laya:8090`、`path` 设置为 `/v1/systemone`、`model` 设置为 `laya-multilingual`、`secret_ref` 设置为 `env:DECISION_API_KEY`。保存后回读 `decision.get`，再以 Chat 格式执行 Auto `route.inspect`；仅保存配置不能证明服务可用。

离线预置、超时、head 预算限制和已验证平台范围见 [服务说明](../services/laya/README.md)。

## 可选：Decider 与 D3 本地决策

Decider 2B 和 D3 使用独立服务、镜像和模型卷，通过现有 Router 决策配置接入。通过 `D3_VARIANT` 选择模型尺寸，默认为 `nano`。权重预置、CPU/GPU 配置、服务别名和 CLI 操作见[本地决策服务说明](../services/decision_common/README.md)。使用预发布镜像前请确认镜像可用，也可使用构建覆盖文件。

## 可选：通过 Mihomo 配置供应商出口

当 Google 等生成模型供应商需要其他网络出口时，使用独立代理容器。先通过线上
`jev-router schema providers.put` 确认支持 `proxy_url`；包含该功能的版本发布前，
使用上方源码构建覆盖文件。即使使用 `latest`，也要以实际运行的 schema 为准。

默认配置路径为 Docker daemon 宿主机上的 `/opt/jev-router/mihomo/config.yaml`。
在该服务器的 `quickstart/` 目录中准备私有文件，保留已有配置：

```sh
sudo install -d -m 700 /opt/jev-router/mihomo
if ! sudo test -e /opt/jev-router/mihomo/config.yaml; then
  sudo install -m 600 mihomo/config.example.yaml /opt/jev-router/mihomo/config.yaml
fi
sudoedit /opt/jev-router/mihomo/config.yaml
```

示例默认拒绝所有请求；启用注释中的订阅供应商，
替换订阅 URL，并将 OUTBOUND 组的 `proxies: [REJECT]` 改为
`use: [private-subscription]`，从自己的节点中选择。请在私有配置中安排可用节点及顺序，
保留 MATCH 指向 OUTBOUND，不添加 DIRECT 兜底。订阅必须提供
[Mihomo 兼容节点](https://wiki.metacubex.one/config/proxy-providers/)。
订阅、下载的节点文件及凭证应保密；Git 忽略 `mihomo/` 下的私有文件，镜像构建也排除
整个 `quickstart/`。Agent 提供占位说明，由用户自行在本地填写订阅秘密。

若使用已有配置，在 `.env` 中将 `MIHOMO_CONFIG_PATH` 设置为该文件在 Docker
宿主机上的绝对路径，也可指向已有的 `quickstart/mihomo/` 下的文件。使用 Portainer
时，在 Stack 的环境变量中设置此变量；其他 Shell 中的 export 不会传给该 Stack。
配置文件必须放在所选 Docker endpoint 的宿主机上，而不是 Portainer 容器内。
通过网页编辑器部署时，将示例内容复制到该宿主机文件中。
挂载保持只读，不会自动创建缺失的文件或目录。

在当前 Shell 选择 Compose 文件集合。使用已支持代理功能的发布镜像时：

```sh
export COMPOSE_FILE=docker-compose.yml:docker-compose.mihomo.yml
```

如果从源码构建（包括功能尚未发布时），则改用以下值，使所有后续操作保留本地镜像：

```sh
export COMPOSE_FILE=docker-compose.yml:docker-compose.mihomo.yml:docker-compose.build.yml
```

随后使用选定的文件集合检查并启动：

```sh
docker compose config --quiet
docker compose run --rm mihomo -t -d /root/.config/mihomo -f /etc/mihomo/config.yaml
docker compose up -d --build
docker compose ps
```

覆盖文件固定官方 Mihomo 镜像版本与 digest，复用 Compose 网络；配置只读挂载，另有
可写缓存卷。不开放宿主机代理或控制端口，不启用 TUN 权限，也不让 Router 启动依赖
Mihomo。网络内其他容器可访问 `mihomo:7890`。启动成功不代表订阅或 Google 连通；
不要分享包含私有订阅 URL 的日志或带凭证的 Compose 渲染输出。

按 [CLI 操作流程](../docs/configuration.md#provider-egress-proxy)，为目标生成供应商配置
`proxy_url: "http://mihomo:7890"`，回读后测试禁用模型，再经授权执行实际 JSON/SSE
验收。也支持 `socks5://mihomo:7890`。供应商真实 API 地址和托管 API Key 保持原值。
其他供应商默认直连，决策服务不受此字段影响。代理失败时不会直接重试同一目标；
显式 `null` 可清除代理，替换时省略字段则保留原值。

后续操作继续使用选定的 `COMPOSE_FILE`，打开新 Shell 时重新设置。发布镜像通过
`docker compose pull` 和 `docker compose up -d` 升级；源码通过
`docker compose up -d --build` 重建升级。修改 Mihomo 私有配置后
只需重建或重启 `mihomo`；通过 CLI/API 修改供应商代理不需重启 Router。
`mihomo_data` 与 `router_data` 分开持久化，也需保密。停止 Mihomo 不会阻止 Router
管理及其他直连供应商工作。
