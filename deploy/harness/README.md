# 当前源码的独立部署

访问地址：<http://172.16.66.249:23000/login>

直接通过 IP 和端口访问，不依赖 DNS 或跳转域名。访问电脑需要能够连接该内网。
本部署的认证、CSRF、登录标记和工作区 Cookie 统一使用 `_harness_23000` 后缀，
可以在同一个浏览器中与 `13000` 实例分别登录，并同时保持登录状态。

## 管理

在仓库根目录运行，始终使用此包装脚本，以固定项目名和配置：

```bash
deploy/harness/compose.sh ps
deploy/harness/compose.sh logs --tail 100 backend
deploy/harness/compose.sh up -d --wait --wait-timeout 300
deploy/harness/compose.sh restart
deploy/harness/compose.sh down
```

`down` 保留数据库和附件卷。容器设置了 `unless-stopped` 重启策略。
上述命令只管理 `multica-harness`，现有的 `multica` 项目由其原配置管理。
不要在本部署上直接运行根目录的 `make selfhost` 或 `make selfhost-stop`，
它们默认使用旧实例的项目名 `multica`。

## 登录和邮件

当前没有配置 SMTP、Resend 或 Google OAuth。按本实例的使用要求，已设置
`APP_ENV=development`。使用用户名和密码注册，邮箱可选，不使用验证码。
旧账号请由管理员按原用户 UUID 初始化用户名和密码，参见[账号设置](../../apps/docs/content/docs/auth-setup.zh.mdx)。

本实例原账号已初始化为 `admin`，保留原用户 UUID、工作区成员身份和历史。
初始随机密码保存在仓库内
`.multica/harness-deploy/password-rollout/existing-account-password.txt`，权限为 `0600`。
请从服务器读取该文件，不要将其纳入 Git 或部署日志。

如需发送邮件，在本目录 `.env` 中设置项目支持的 `SMTP_*` 或
`RESEND_API_KEY` / `RESEND_FROM_EMAIL`，然后执行：

```bash
deploy/harness/compose.sh up -d --no-deps backend
```

密钥保存在权限为 `0600` 的 `.env` 中，未纳入 Git。请保留该文件，尤其是
`JWT_SECRET`、数据库密码和 `MULTICA_VCS_SECRET_KEY`。当前为内网 HTTP 入口；
如需公网使用，应先配置自己的域名和 HTTPS，并同步更新 `.env`
中的访问地址及 nginx 的域名配置。

## 隔离与健康检查

本实例使用 Compose 项目 `multica-harness`、网络 `multica-harness_default`，数据卷为
`multica-harness_pgdata`、`multica-harness_backend_uploads` 与
`multica-harness_backend_assets`。只发布 `23000` 端口，PostgreSQL、API 和前端容器
不单独发布端口。认证密钥与其他实例独立。

资产目录和版本记录保存在本实例 PostgreSQL；托管的数据集和模型文件保存在独立私有卷
`multica-harness_backend_assets`，容器内路径为 `/app/data/assets`，不复用任务附件目录。
本实例使用单主机 `local` 存储，在本目录 `.env` 中设置
`ASSET_STORAGE_BACKEND=local` 与 `ASSET_STORAGE_LOCAL_DIR=/app/data/assets`。
备份时须同时保护数据库与资产卷，步骤见[资产备份与恢复](../../docs/engineering/unified-asset-management-operations.zh.md)。
真实训练默认关闭，接入执行器前按[训练部署说明](../../docs/engineering/unified-asset-management-training.zh.md)另行配置。

```bash
curl --noproxy '*' -fsS http://172.16.66.249:23000/readyz
deploy/harness/compose.sh ps
systemctl --user status multica-daemon-harness.service
```

`readyz` 应报告数据库及迁移检查为 `ok`，四个容器应健康，内置运行时在线并上报
`deepseek-harness-v1`。当前部署清单位于 `.multica/harness-deploy/current-runtime-rollout`
指向目录的 `release.json`；核对 daemon 实际进程、二进制和生命周期插件哈希，不能只看
版本标签。生产证据及备份位于被忽略的 `.multica/harness-deploy/`。

## 备份、构建和更新

更新前备份独立数据库、附件卷、宿主工作副本、官方会话目录和部署配置，保护文件权限。
切换执行实现前还须排空活动任务，详见 [运行文档](../../docs/engineering/deepseek-harness-runtime.zh.md#从旧实现切换)。
不得通过恢复旧数据库覆盖更新后的业务数据；迁移回退不等于完整业务回退。

在本目录 `.env` 中设置 `MULTICA_IMAGE_TAG` 和 `MULTICA_BUILD_VERSION`，再从仓库根目录运行：

```bash
MULTICA_BUILD_VERSION=harness-<version> deploy/harness/build.sh
deploy/harness/compose.sh up -d --wait --wait-timeout 300
```

显式构建版本必须与 `.env` 一致。backend 启动时自动迁移本实例数据库。构建脚本生成
服务端、完整 CLI 分发包与 `account-admin` 管理工具，不会自动替换宿主 daemon。
宿主更新先排空运行并停止用户服务，再安装 CLI 及其相邻完整 `harness-runtime/`，重启
服务并核对实际哈希和在线能力。回滚须恢复同一套 CLI 与运行包，特别是生命周期插件。

本地构建使用校验过的 Go 工具链与独立缓存，位于 `.multica/harness-deploy/`；Go 依赖
通过 `goproxy.cn` 下载并保持校验。容器使用 Debian glibc，前端保留 pnpm 锁文件及其
引用的移动端补丁，不构建移动端应用。构建需要 curl、tar、Git、Docker、Node、npm
和 Linux x86_64；完整内置 CLI 的开发构建命令为根目录 `make build`。

使用独立环境文件构建候选镜像时，为 `build.sh` 与 `compose.sh` 设置同一个
`MULTICA_HARNESS_ENV_FILE` 绝对路径。

构建成功及 `up --wait` 健康检查通过后，包装脚本会自动清理本部署的历史应用镜像和
非主服务的已停止候选容器。保留后端、前端各自最新构建、当前配置指定的镜像，以及
任意现存容器仍在使用的镜像。升级失败时不清理；旧版本成功替换后不再保留本地回滚镜像。
清理不涉及数据库、附件、资产数据卷、其他 Compose 项目或全局构建缓存。
构建额外需要 Python 3；清理失败会返回非零状态，但不会撤回已完成的构建或部署。

可以单独查看和执行清理：

```bash
python3 deploy/harness/cleanup.py --dry-run
python3 deploy/harness/cleanup.py
```

使用候选环境文件时，清理命令同样设置 `MULTICA_HARNESS_ENV_FILE`。

## 模型与权限

工作区 **设置 → 模型** 管理兼容 Chat Completions 或 Responses 的 API。填写提供方
实际支持的模型、协议、输出限制和能力。「测试连接」通过服务端相邻的完整官方运行包
（或 `MULTICA_HARNESS_DIR`）验证文本、工具调用及结果续接；启用图片时同时验证原图
和工具返回图片。每次模型请求最多等待三分钟，普通检查最多三次请求，图片检查最多
五次请求，均计入工作区额度，不自动重试或执行业务任务。短测试不会验证声明的上下文
容量上限或大请求上传速度。编辑时密钥留空会保留已保存值；密钥由
`MULTICA_VCS_SECRET_KEY` 加密。
服务端 `MULTICA_LLM_UPLOAD_TIMEOUT` 设置连接与请求上传期限，默认 `60s`，
支持不超过 `5m` 的正时长，例如 `180s`。对工作区模型同样生效，不改变模型推理
和流式响应的等待限制。根据上传实测值调整；网络丢包或响应流中断仍需修复对应链路。
任务首次使用时固定加密模型快照，后续修改供新的运行使用，不改写失败历史。

智能体只配置 `write_files` 与 `shell`，受宿主 `MULTICA_NATIVE_ALLOW_WRITE` 和
`MULTICA_NATIVE_ALLOW_SHELL` 限制。启用 shell 的普通运行通过 `DSH_MULTICA_ENV`
取得配置的业务环境；Python 技能脚本先加载该 JSON，再按原变量名访问服务，禁止打印
内容。模型网关密钥不进入 shell，受限预标注任务不提供业务环境。

议题更新使用 `PUT /api/issues/{id}`，在 `body` 中提供变更字段和当前 revision。
评论触发运行回复当前议题时须使用触发评论或合并评论作为 `parent_id`。缺失请求体或
不匹配的父级在宿主发送前拒绝；不自动重投写入。会话恢复、文件权限与取消清理边界
见 [开发者说明](../../server/internal/daemon/NATIVE_RUNTIME.md)。

## CVAT 预标注

普通智能体通过绑定技能访问外部 CVAT；平台托管逐裁片工作流另外需要服务端
`MULTICA_PREANNOTATION_CONNECTIONS_JSON`。该连接未配置时托管流程关闭，不代表
智能体技能无法调用外部 API。启用前应验证 CVAT 写入不会覆盖并发人工修改。
完整清单、AI 基线、导入回读及人工审核要求见 [CVAT 流程](../../docs/engineering/cvat-agent-workflow.zh.md)。

## 验证

先完整构建并运行 [运行文档中的假模型检查](../../docs/engineering/deepseek-harness-runtime.zh.md#验证)，
再核验登录/Cookie 隔离、模型和任务查询、当前迁移、运行时能力及配置。相关检查应明确
使用哪个构建包、是否包含数据库测试及跨平台运行；不沿用旧引擎的测试结论。
