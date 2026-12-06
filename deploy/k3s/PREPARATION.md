# NoGraph 服务器部署准备清单（K3s 单节点）

> 状态：准备阶段。第 2 节中现在能做的（2.1、2.2、2.5）已完成；尚未开始编写清单（manifests）。
> 依据：仓库 `bfe6210` 时的 [`docker-compose.yml`](../../docker-compose.yml)、各服务的 Dockerfile、配置、健康检查与限流代码。
> 日期：2026-12-06

## 目标

在一台服务器上用 **K3s** 开一个单节点集群，部署整个 NoGraph 平台。“每个服务一个 Pod”指以下每个组件各运行一个 Pod：

| 组件 | 角色 | K8s 资源 |
| --- | --- | --- |
| auth | 令牌签发与校验（HTTP 8080，gRPC 9090） | Deployment ×1 |
| forum | 论坛（HTTP 8080，gRPC 9090） | Deployment ×1 |
| chat | 聊天与通知收件箱（HTTP 8080，gRPC 9090） | Deployment ×1 |
| postgres | 三个数据库：`nograph_auth` / `nograph_forum` / `nograph_chat` | StatefulSet ×1 + PVC |
| rabbitmq | 令牌事件、通知、删帖事件 | StatefulSet ×1 + PVC |
| redis | 限流、令牌缓存、在线状态、socket 扇出（都可重建） | Deployment ×1，无持久化 |

```
              Internet
                 │ 80 / 443
                 ▼
        Traefik Ingress (K3s 自带, TLS)
        │              │              │
 auth.<域名>      forum.<域名>     chat.<域名>
        ▼              ▼              ▼
     auth:8080     forum:8080     chat:8080
        ▲  gRPC 9090 (仅集群内) ▲
        └──── forum / chat ─────┘
                 │
     postgres:5432   redis:6379   rabbitmq:5672   (仅集群内)
```

---

## 1. 需要决定 / 提供的事项

在动手写清单前需要确定。每项填好“决定”一栏。

| # | 事项 | 说明 / 建议 | 决定 |
| --- | --- | --- | --- |
| 1 | **服务器规格、系统、CPU 架构** | K3s 本身约需 2 核 / 2 GB，再加 Postgres、RabbitMQ 和三个服务，建议 **2 vCPU / 4 GB / 40 GB SSD**，Ubuntu 22.04/24.04 或 Debian 12。架构（amd64 还是 arm64）决定镜像按哪个平台构建。 | |
| 2 | **域名** | 需要**三个子域名**：`auth.` / `forum.` / `chat.<域名>`，A 记录指向服务器。不能用一个域名按路径分流：forum 和 chat 都有 `/ws`，而且各服务的路由都挂在根路径。 | |
| 3 | **TLS 证书** | K3s 自带的 Traefik 可以直接申请 Let's Encrypt 证书，需要 80/443 端口开放。Traefik 用 Go 编写，Go 默认协商混合后量子密钥交换（X25519MLKEM768），因此遗留的后量子 TLS 待办可能自动满足，部署后实测确认。 | |
| 4 | **镜像如何到服务器** | 二选一：推到 GHCR（私有或公开）；或不用仓库，`docker save` → 拷贝 → `k3s ctr images import`。每个镜像用 git SHA 作标签，不用 `latest`。 | |
| 5 | **GitHub OAuth 应用** | 建议新建一个生产用 OAuth 应用（本地那个保留）；或修改现有应用。回调地址：`https://auth.<域名>/auth/github/callback`。Google 登录可选。 | |
| 6 | **数据** | 全新的空库（首次登录创建管理员，与本地重置后相同），或把本地数据 `pg_dump` 后恢复到服务器。 | |
| 7 | **备份** | Postgres 定时 `pg_dump`（CronJob）。需要定：备份放在哪（服务器本地目录 / 对象存储）、保留几份。 | |
| 8 | **清单组织方式** | 建议纯 YAML + **Kustomize**（kubectl 内置，无需额外安装）；Helm 对这个规模偏重。 | |

---

## 2. 部署前要改的代码 / 仓库

- [x] **2.1 客户端 IP 信任（安全问题，必须修）**（2026-12-06 已修）
  原问题：三个服务都挂了 chi 的 `middleware.RealIP`，它无条件信任 `True-Client-IP` / `X-Real-IP` / `X-Forwarded-For`，限流再用这个地址分桶。放到 Traefik 后面，任何人都能伪造这些请求头，每个请求换一个新的限流桶。这样不需要登录的接口就失去了按 IP 的限流，包括恢复码相关的接口。
  修法：三个服务改用新的 `internal/api/realip` 中间件，配合新配置 **`TRUSTED_PROXIES`**（逗号分隔的 IP / CIDR）：
  - 只有连接来自 `TRUSTED_PROXIES` 中的地址时才读转发头，而且只读 `X-Forwarded-For`，从右往左取第一个不受信任的地址作为客户端。
  - `X-Real-IP` 和 `True-Client-IP` 一律不读：Traefik 会把客户端自己发的 `True-Client-IP` 原样透传。
  - 未设置时不信任任何转发头。写错（无法解析）或写成 `0.0.0.0/0` 时服务拒绝启动。
  - 启动日志会打印当前设置。

  已验证：
  - 单元测试与路由测试通过；把路由换回 chi 的 `RealIP`，新测试会失败。
  - 本地 compose 实测：伪造地址的请求照样被限流（auth 50 个请求中 17 个 429，forum 120 个中 40 个 429），日志记录的是真实连接地址。
  - **清单里要设** `TRUSTED_PROXIES=10.42.0.0/16`（K3s 默认的 Pod 网段，Traefik 在其中）。
  - [ ] Traefik 的 Service 设 `externalTrafficPolicy: Local`，保留真实来源 IP（写清单时做）。
- [x] **2.2 迁移打进镜像**（2026-12-06 已完成）
  - 每个服务的 Dockerfile 新增 `migrations` 阶段（`migrate/migrate:v4.19.0` + `COPY migrations`，以 uid 65534 运行），用 `--target migrations` 构建。不带 `--target` 时仍然构建服务本身。
  - compose 的三个迁移容器改用这些镜像，本地每次 `docker compose up` 都在用 K8s 将要运行的同一个镜像。
  - CI 会构建迁移镜像，并核对其中的迁移文件与仓库一致。
  - golang-migrate 会给数据库加锁，并发执行是安全的。
- [x] **附带修复：镜像用户改为数字 UID**（2026-12-06）
  在一个临时 K3s（v1.34.1）里实测发现：服务镜像原来写的是 `USER nonroot:nonroot`（用户名），开启 `runAsNonRoot: true` 时 kubelet 拒绝启动（`image has non-numeric user (nonroot), cannot verify user is non-root`）。
  现在三个 Dockerfile 都改为 `USER 65532:65532`（即 distroless 的 nonroot 用户）。复测已能正常启动；CI 也会检查两类镜像都以非 root 的数字用户运行。
- [ ] **2.3 Postgres 初始化脚本**
  [`deploy/postgres-init.sql`](../postgres-init.sql)（创建 forum、chat 两个库）放进 ConfigMap，挂载到 `/docker-entrypoint-initdb.d`。只在数据卷首次初始化时执行。
- [ ] **2.4 生产环境配置**
  - `APP_ENV=production`
  - `PUBLIC_BASE_URL=https://auth.<域名>`。auth 也据此决定 Cookie 是否带 `Secure` 标记（`auth.go` 中的 `secureCookies`）。
  - 如有网页前端：填 `CORS_ALLOWED_ORIGINS`、`SPA_REDIRECT_URL`。
  - `TRUSTED_PROXIES=10.42.0.0/16`（见 2.1）。
  - gRPC 地址（`auth:9090` 等）在 K8s Service 同名的前提下可以不变。

  等第 1 节的域名确定后，写清单时一并完成。
- [x] **2.5 镜像版本**（2026-12-06 已完成）
  新增 [`deploy/build-images.sh`](../build-images.sh)：一次构建全部 6 个镜像（3 个服务 + 3 个迁移），标签为 12 位 commit SHA，同时作为 `VERSION` 写进二进制，由 `/readyz` 报告。
  - `--platform linux/amd64|linux/arm64`：按服务器架构构建。Dockerfile 已改为交叉编译（`--platform=$BUILDPLATFORM`），arm64 不需要模拟，约 1 分钟。
  - `--registry R --push`：推到镜像仓库。
  - `--save DIR`：存成一个 tar，服务器上用 `sudo k3s ctr images import <文件>` 导入。已在临时 K3s 里实测导入，并成功用导入的镜像运行 Pod（`imagePullPolicy: Never`）。
  - `services/` 有未提交改动时拒绝构建；`--allow-dirty` 改用 `<sha>-dirty` 标签。
- [ ] **2.6（可选）CI 推送镜像**
  GitHub Actions：合并后自动构建并推送镜像。等第 1 节第 4 项（是否用镜像仓库）决定后再做。CI 目前只构建、不推送。

---

## 3. 要编写的集群清单（命名空间 `nograph`）

| 资源 | 内容 | 完成 |
| --- | --- | --- |
| **Namespace** | `nograph` | [ ] |
| **Secret** | 由 `.env` 生成，**不进仓库**：`POSTGRES_PASSWORD`、`RABBITMQ_PASSWORD`、`INTERNAL_GRPC_SECRET`、`GITHUB_CLIENT_ID` / `GITHUB_CLIENT_SECRET`、`FIRST_SUPERUSER_GITHUB_EMAIL`。`DATABASE_URL` / `AMQP_URL` 在 env 中用 K8s 的 `$(VAR)` 插值从密码拼出。 | [ ] |
| **ConfigMap** | 非机密配置；Postgres 初始化脚本。 | [ ] |
| **postgres** | StatefulSet ×1，PVC 用 K3s 自带的 local-path 存储，`pg_isready` 探针。 | [ ] |
| **rabbitmq** | StatefulSet ×1 + PVC。**主机名 / 节点名必须固定**，否则重启后起的是一个空节点，队列里积压的工作就丢了（compose 文件对此有专门说明）。StatefulSet 的 `rabbitmq-0` 能保证这一点。 | [ ] |
| **redis** | Deployment ×1，不持久化，与 compose 一致。 | [ ] |
| **auth / forum / chat** | 各一个 Deployment ×1：<br>• 迁移 initContainer<br>• 端口 8080（HTTP）、9090（gRPC）<br>• 存活探针 `/healthz`，就绪探针 `/readyz`<br>• 资源 requests / limits<br>• `runAsNonRoot: true`（镜像已改为数字 UID，见 2.2 附带修复）、只读根文件系统<br>• env 带 `TRUSTED_PROXIES=10.42.0.0/16`<br>• SIGTERM 优雅退出（代码已实现），配合 `terminationGracePeriodSeconds` | [ ] |
| **Service** | 全部 ClusterIP。gRPC 9090、Postgres、Redis、RabbitMQ **不对外暴露**。 | [ ] |
| **Ingress** | 三个域名 → 各服务 8080，启用 TLS。Traefik 默认支持 WebSocket。 | [ ] |
| **NetworkPolicy** | K3s 默认执行 NetworkPolicy。auth 的 9090 没有鉴权，只允许 forum、chat 访问；数据库和消息队列只允许应用 Pod 访问。 | [ ] |
| **备份 CronJob** | 定时 `pg_dump`，按第 1 节第 7 项的决定存放与轮转。 | [ ] |

**发布顺序：**

- 迁移先于服务：由 initContainer 保证。
- **升级时先发 chat，再发 forum。** forum 按顺序发送事件；chat 还没建好 `chat.thread-events` 队列时，`thread.deleted` 会停在 forum 的 outbox 里，并挡住它之后的通知。首次部署两者同时启动，这个等待很短，无害。

---

## 4. 服务器准备

- [ ] 系统更新、时间同步（NTP）、SSH 密钥登录（关闭密码登录）。
- [ ] 防火墙：
  - 对外开放：22、80、443。
  - **6443（K8s API）不对公网开放**：通过 SSH 隧道使用，或只允许你的 IP。
  - 9090、5432、5672、6379 永不对外。
- [ ] 安装 K3s（单节点 server）：
  ```sh
  curl -sfL https://get.k3s.io | sh -
  sudo k3s kubectl get nodes
  ```
- [ ] 把 `/etc/rancher/k3s/k3s.yaml` 拷到本机（WSL）的 `~/.kube/config`，把其中的 `server:` 改成隧道地址，在本机用 `kubectl` 操作。
- [ ] 本机工具：`kubectl`；可选 `k9s`。
- [ ] 确认 local-path 存储所在磁盘（默认 `/var/lib/rancher/k3s/storage`）空间充足。

---

## 5. 上线后的验证

- [ ] 所有 Pod Running；迁移 initContainer 退出码 0；三个服务 `/readyz` 返回 200 且版本号正确。
- [ ] CLI 指向新地址：
  ```sh
  nograph config set auth-url  https://auth.<域名>
  nograph config set forum-url https://forum.<域名>
  nograph config set chat-url  https://chat.<域名>
  nograph status
  ```
- [ ] 浏览器登录创建管理员，首个令牌带全部 4 个权限（`nograph whoami`）。
- [ ] RabbitMQ 队列已建好：`forum.auth-events`、`chat.auth-events`、`chat.notifications`、`chat.thread-events`，以及各自的 `.dead` 队列。
- [ ] 重走本地验证过的主要路径：发帖、回复与通知、实时 watch / attach、挂起与恢复令牌、删除令牌后的清理、删帖后聊天室解绑。
- [ ] 限流按真实客户端 IP 生效，伪造的 `True-Client-IP` / `X-Forwarded-For` 不能换桶（验证 2.1）。
- [ ] TLS 证书有效，自动续期已配置；检查协商到的密钥交换组（后量子）。
- [ ] 从备份恢复一次，确认备份可用。
- [ ] 重启服务器，确认一切自动恢复且数据完好。

---

## 下一步

1. 填好第 1 节的“决定”一栏。最关键的是域名、服务器架构、镜像交付方式和 OAuth 应用。
2. ~~修复 2.1，完成 2.2–2.5~~：2.1、2.2、2.5 已完成；2.3、2.4 随清单一起做；2.6 等第 4 项决定。
3. 按第 3 节编写清单，放在本目录（`deploy/k3s/`）。
