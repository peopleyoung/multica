# 智能体驱动的数据处理与站内标注开发设计

## 目标与范围

数据与标注工程师通过 Multica 智能体处理工作区数据。智能体调用已授权工具检查资产、解压数据、抽取视频帧、处理数据质量问题、派发站内标注任务，并为人工审核准备资产候选版本。工作区管理员可安装自研 Plugin，在 AI 团队工作台为指定智能体绑定其中的工具。Multica 原生处理和标注工具使用同一能力目录和绑定机制。标注人员使用 Multica 自带的标注页，工作区管理员在现有资产管理中发布审核通过的候选版本。

流程复用工作区的任务、智能体会话、标注页和资产管理入口。智能体负责确认参数、调用工具和报告结果。Multica 服务端持久跟踪托管数据处理运行。平台 worker 执行原生处理，外部 Plugin 端点执行自研处理逻辑。原生运行支持提交、查询、暂停、恢复和取消。外部运行的接口见[外部 Plugin 处理托管资产](#外部-plugin-处理托管资产)。

## 当前实现与缺口

| 能力 | 当前实现 | 本设计补充 |
| --- | --- | --- |
| 资产管理 | 工作区级数据集/模型、版本、文件声明、托管对象收据、manifest digest、发布、审核状态、血缘和审计 | 处理和标注均引用具体资产版本。转换产物和标注发布候选写入资产草稿版本 |
| 大文件传输 | 资产上传支持分片、续传、封存及大小和 SHA-256 核验 | 服务端执行器以资产存储为输入/输出，不要求通过模型上下文传输文件内容 |
| 数据处理任务 | 已支持持久化运行、幂等创建、状态控制、资产版本/清单校验、`inspect` 文件哈希与去重报告、`clean` 图片头信息/尺寸及完整像素解码检查、受限 ZIP 解压、固定 FFmpeg 视频抽帧和预览工具；处理进度持久化，完整转换产物写入私有 staging 并带摘要校验，重试可从已完成处理阶段恢复并继续上传；运行时限与调度时限一致；staging 对象已登记资产清理账本，30 天后由资产清理任务回收。PostgreSQL 集成测试已验证过期 staging 回收和仍被活动收据引用的对象不会被删除 | 无 |
| 标注页 | 本地模式支持图片矩形框、多边形、标签、撤销/重做和 JSON 导入导出。服务端任务模式支持固定已核验的图片样本、领取、云端草稿、不可变提交快照、校验报告、审核、返工、取消、源数据失效时的任务失败转换及资产候选版本追踪。候选打包已改为持久运行并在任务状态中报告进度。Playwright 已验证另一位成员接手返工样本并重新提交，以及候选准备、审核和资产发布 | PostgreSQL 集成测试验证 worker 上传期间可通过任务查询读取持久化进度 |
| 智能体资产 tools | Native 智能体支持资产搜索、详情、版本、文件清单和血缘的只读查询。原生处理和标注工具按实际发起成员授权。处理运行、标注任务及候选版本持久保存发起 AgentTask 和能力快照 ID。Native 数据工具、agent HTTP hook 和 Plugin MCP 工具调用写入统一持久审计，仅存摘要和执行元数据。智能体扩展能力页按智能体分页展示调用结果、耗时及输入/输出摘要 | Playwright 已覆盖原生能力选择、绑定、停用、启用、移除，以及审计空状态、有记录展示和翻页 |
| CVAT 预标注 | 有独立的外部 CVAT 接入和预标注工作流 | 此功能不调用 CVAT，也不依赖其凭据或连接 |
| 可扩展 Plugin tools | Plugin manifest 支持 agent-trigger HTTP hook。MCP transport 支持发现工具并由管理员按名称、schema digest 和托管资产声明审批。Native 运行在 claim 时按智能体绑定固定授权快照。普通 HTTP hook 和 MCP 工具已接入现有调用代理，Plugin MCP broker 在转发调用前复核当前会话的远端 schema 和实时授权。扩展能力目录及智能体绑定页展示托管资产的执行模式、结果类型、资源参数、所需 scopes 和依赖工具。Native 数据工具、agent HTTP hook 和 Plugin MCP 调用写入统一持久审计，原始输入及响应不落库；智能体扩展能力页提供审计查询 | HTTP hook 和 MCP 托管资产调用均接入托管运行登记、短期 grant、受限资产 API、产物上传及完成回调。Playwright 已覆盖外部 Plugin 安装、MCP 工具发现与审批、Native 智能体绑定，以及审计空状态、有记录展示和分页。托管资产执行及传输已由 PostgreSQL/HTTP 集成测试覆盖 |

本地标注模式将图片 data URL 和形状存入 IndexedDB，图片上限为每张 20 MiB、每项目最多 100 张和总计 100 MiB。服务端任务模式从资产存储读取每张不超过 20 MiB 的图片，批次上限由任务接口控制，草稿和提交记录写入服务端。

资产系统分别记录文件核验、人工审核、发布和训练授权。文件大小和 SHA-256 经托管对象读回核验后形成 manifest digest。标注候选版本发布时要求人工审批通过、版本仍处于冻结 revision、manifest 摘要一致且所有文件都有有效托管对象收据。候选准备、批准、返工和发布均记录候选事件。资产详情按版本展示候选记录、对应标注任务及相关处理运行，来源数据版本沿用资产血缘关系。

## 用户流程

1. 工程师在任务或智能体会话说明来源、处理意图、抽帧参数、样本筛选要求、标签及标注要求。
2. 智能体读取工作区资产目录，确认输入数据集及精确版本。对外部来源先通过现有方式登记或导入资产。工具不接受任意服务器路径。
3. 智能体提交处理请求。原生 `inspect` 和 `clean` 生成检查报告，原生解压和视频抽帧生成数据文件。转换完成后，原生 worker 将输出写入私有 staging，重试时核验已完成的 staging 文件并恢复上传。转换中途退出则重新执行转换。预览根据选定文件和配置给出估算及资源上限。自研工具接入托管资产后，由外部 endpoint 执行自定义处理规则。
4. 转换产物登记为同一数据集资产的新草稿，记录输入版本和处理清单。文件封存可先生成 manifest digest，运行达到 `succeeded` 后才开放草稿编辑和资产发布。下一次处理预览、处理运行和标注任务还要求草稿当前已核验。
5. 智能体分页读取已就绪的转换草稿或已核验源版本的文件清单，按质量报告或业务需求选择图片 file ID，创建站内标注任务。任务固定样本快照、标签 schema、标注要求和分配策略。
6. 创建成功后，标注任务进入 `open` 并开放样本领取。智能体在原任务或会话回传标注链接。标注人员通过链接进入工作区标注页，领取样本、标注、保存并提交。平台支持自动保存和中断后恢复。
7. 智能体可先调用校验工具查看样本覆盖、文件清单、标签、几何和结果哈希。准备候选时，服务端校验当前提交快照，通过后在同一数据集资产下创建并冻结候选草稿版本，保留原始版本、预处理版本和标注任务之间的来源关系。
8. 任务创建者或工作区 owner/admin 在 Multica 中审核该候选版本及对应的标注提交快照，对精确摘要记录结论。审核通过后，资产管理员在现有资产详情页确认发布；返工则使候选失效并回到标注修订流程。
9. 发布后的版本可从现有资产目录筛选、下载、查看审核/核验状态，并通过血缘回溯到源资产和处理运行。

## 系统结构

```mermaid
flowchart LR
    A[任务或智能体会话] --> B[Native 智能体工具]
    B --> C[工作区授权与工具适配]
    C --> D[持久数据处理运行]
    D --> E[平台 worker 执行原生操作]
    D --> X[自研 Plugin 执行]
    E --> P[源版本检查报告]
    E --> F[资产存储与新草稿版本]
    X -.-> F
    X -.-> P
    C --> G[站内标注任务]
    F --> G
    P --> G
    G --> H[现有标注页]
    H --> I[服务端标注结果]
    I --> J[结果校验]
    J --> K[冻结候选资产版本与 manifest]
    K --> L[人工审核并签收摘要]
    L --> M[现有资产管理发布]
```

### 执行模块

服务端数据任务模块负责持久状态、租约、重试、取消、进度持久化、运行审计、幂等和产物登记。Native 数据处理终态在同一事务中登记为运行补充消息，提交后通过 WebSocket 提示正在运行的智能体领取结果；未协商补充消息能力或任务已结束时，智能体仍可轮询状态工具。模块接口面向业务操作，不暴露任意 shell 字符串或操作系统路径。处理器接收由服务端授权的数据流和经 schema 校验的选项，输出文件流、清单及结构化报告。

Native Harness 工具适配器负责参数 schema、运行身份绑定、请求大小限制及调用工作区接口。创建处理运行或标注任务时使用 `idempotency_key`，控制已有运行和准备候选时使用 `expected_revision`。创建记录时保存授权成员、AgentTask 和能力快照 ID。主动校验可以为同一提交生成多份报告。

`task_token` 保留运行时所有者身份，用于验证智能体和运行。创建资产处理或标注任务时，服务端仍按 AgentTask 的 `originator_user_id` 检查成员和资源权限，并用该授权成员登记 `created_by`。任务受理后，Native worker 和 Plugin 托管资产 grant 使用绑定到具体运行、租约或短期 grant 的限定服务身份，不依赖该成员持续留在工作区。每次操作继续校验固定文件范围、运行状态和能力撤权。已有明确触发成员的自动运行沿用同一授权规则；缺少可验证发起成员的运行继续拒绝。

检查、解压和视频抽帧会创建持久任务并立即返回运行 ID。候选打包同样先创建持久准备运行，再由调度器领取，任务查询返回准备 ID、状态、进度和候选结果。任务租约过期后可由调度器重新领取，重复准备请求依据任务 revision 和提交快照返回同一准备运行。候选打包上限沿用单文件存储上限和 2 小时 worker 时限。ZIP 完成后立即写入私有对象 staging 并保存大小及摘要，租约重领后先校验并恢复 ZIP，再继续资产 multipart 上传，已登记的相同分片可复用。

### 站内标注任务与标注页

标注任务域将批次、样本快照、标注 schema、标注说明、分配、领取、结果、提交和审核作为服务端业务数据保存。任务固定来源版本 ID、manifest digest、样本文件 ID 和 SHA-256。源资产草稿的编辑沿用资产管理权限。检测到来源版本清单或固定样本文件发生不可恢复变化时，任务进入 `failed`，并在同一事务中使正在准备或待审核的候选版本失效、拒绝候选资产版本并记录事件。普通 revision 冲突及尚未完成的数据处理输出仍可刷新或重试，不会将任务永久失败。

标注页在保持当前无任务入口可用的基础上增加任务模式。任务模式通过工作区标注路由 `/{slug}/annotations?task={taskId}` 打开固定批次，向有访问权的成员提供样本预览、标签和标注 schema。草稿写入服务端，并使用版本号或 etag 检测并发修改。提交后创建不可变结果快照，重开已提交任务时不得静默改写原快照；返工通过新修订或新任务完成。任务级 `assignee` 若有值，限定可领取样本的成员；为空时，所有已获任务访问权的成员均可领取未领取样本。`claim` 为样本级领取操作，每次领取一个未领取样本，不锁定整批任务。每次新领取都会增加任务 revision；请求携带预期 revision，同一成员重试时幂等返回其当前领取的样本。

首期任务分配可采用人工指定标注人和显式领取，避免引入复杂的自动派发算法。目标状态模型包含 `open`（待领取）、`in_progress`（进行中）、`submitted`（样本已提交，等待校验和候选版本准备）、`in_review`（候选版本待人工审核）、`changes_requested`（返工）、`accepted`（关联候选版本已通过人工审核）、`cancelled`（已取消）和 `failed`（任务级失败）。当前已接入从 `open` 到 `accepted` 的主流程以及 `cancelled` 状态转换；来源版本清单或固定样本文件不可恢复变化时，由服务端自动转为 `failed`，并使未完成候选失效。样本级失败单独记录，不改变整批任务状态。状态转换需要校验 actor 权限、当前 revision 和未完成工作，具体转换见状态模型。当前审核、返工和取消权限统一为任务创建者或 workspace owner/admin；标注 assignee 仍只负责领取和修改自己领取的样本，不能因此获得审核权。

智能体创建任务时可不指定 assignee，留待有任务访问权的成员领取样本；若指定 assignee，服务端必须验证该成员属于当前 workspace 且有权访问该资产和标注任务。模型传入的成员 ID 只是候选值，不能替代服务端授权检查。

## 智能体 tools

工具描述领域操作，字段上限和业务范围由服务端 schema 再校验。建议逐步提供下列工具。

| 工具 | 行为 | 副作用 |
| --- | --- | --- |
| `multica_search_assets` | 按条件分页搜索工作区数据集和模型资产 | 无 |
| `multica_get_asset` | 查询资产声明及指定版本的发布、核验、审核状态 | 无 |
| `multica_list_asset_versions` | 分页列出资产版本及状态 | 无 |
| `multica_list_asset_files` | 复用资产文件清单 API，按 `asset_id` 与 `version_id` 分页返回文件 ID、相对路径、媒体类型及核验信息 | 无 |
| `multica_get_asset_lineage` | 分页查询资产版本的直接来源关系 | 无 |
| `multica_inspect_dataset` | 创建持久化 `inspect` 运行，对固定版本文件计算哈希并生成去重报告；图片头信息和尺寸检查由 `clean` 运行执行 | 创建运行记录 |
| `multica_preview_data_operation` | 以版本 ID 和操作选项返回固定输入文件清单、输入规模、可计算的产物数量估算、输出上限及警告，不执行过滤或转换 | 无，预览工作有时限和配额 |
| `multica_start_data_operation` | 提交 `clean`、`unzip` 或 `extract_video_frames` 任务，固定输入版本、选项和幂等键。`inspect` 使用 `multica_inspect_dataset` | 创建持久运行。转换操作另建目标草稿 |
| `multica_get_data_operation` | 查询状态、进度、告警、失败样本和结果版本 | 无 |
| `multica_control_data_operation` | 原生运行可按动作暂停、恢复或取消任务，并要求目标 revision；外部 Plugin 运行首期只允许查询和取消 | 改变任务状态 |
| `multica_create_annotation_task` | 根据固定资产版本、文件清单、label schema、指南及 assignee 创建内部标注批次 | 创建持久标注任务 |
| `multica_get_annotation_task` | 查询批次状态、样本计数、来源资产版本、标注页面链接及候选准备状态、进度和已完成结果 | 无 |
| `multica_cancel_annotation_task` | 按当前 revision 取消标注批次，使未提交样本停止编辑并使待审核候选失效 | 改变任务状态；候选版本进入 `invalidated` |
| `multica_validate_annotation_task` | 对固定提交快照执行源清单、样本覆盖、标签、几何和提交哈希校验，并持久化报告 | 创建校验报告 |
| `multica_prepare_dataset_release` | 受理校验通过的提交快照打包，返回准备运行 ID；通过 `multica_get_annotation_task` 查询进度与完成结果 | 创建持久准备运行；worker 完成时创建并冻结候选版本；不发布 |

不向智能体开放 `multica_publish_dataset` 自动发布能力。发布沿用资产管理的 owner/admin 权限和现有页面。后续若明确需要无人值守发布，应另外定义策略、审计和撤销机制。

## 可扩展能力包与智能体授权

数据处理和站内标注作为首批可配置能力，采用与后续扩展一致的 Plugin 能力模型。用户可以开发并托管自己的 Plugin，按工作区安装和授权，再在 AI 团队工作台的智能体详情中把其中的工具绑定给指定智能体。每次运行首次领取时固定已绑定且已获授权的工具集合。运行期间按下文的撤权规则限制调用。新增能力通过安装或升级能力包并绑定所需工具接入。

这里的“能力包”沿用现有 Plugin manifest、安装、scope 授权和 hook 调用机制。Plugin 通过声明式 manifest 接入，由作者控制的 HTTPS endpoint 提供实现；Multica 不接收任意二进制，也不在服务端执行用户上传代码。需要一组动态 tools 时可使用 MCP transport。Multica 原生实现的数据处理和标注操作可由受控的 first-party provider 提供同一份能力声明和 tool 契约。

### 能力包契约与接入方式

工作区安装记录保存已选 Plugin 版本和 manifest。外部条目从 manifest 的 agent-trigger hook 生成，原生条目来自服务端注册。HTTP 条目对应一个工具，MCP 条目包含通过名称和 schema digest 审批的工具。外部 endpoint、网络域名和凭据沿用 Plugin manifest、`net:` scope 与密钥配置。运行快照固定 endpoint 声明和调用契约。若业务要求重放时固定远端实现，Plugin 作者还须提供不可变的实现版本选择，由快照记录该版本。

| 接入类型 | 工具契约来源 | 适用情况 | 授权与变更控制 |
| --- | --- | --- | --- |
| 固定 schema 的 agent-trigger hook | Plugin manifest 中声明的 hook 描述和 input schema | 一个业务动作对应一个明确 tool，适合用户自建业务能力 | workspace 管理员安装并授权 Plugin；智能体绑定具体 hook；Plugin 版本变化重新确认绑定 |
| MCP transport | 远端 MCP server 的发现结果 | 能力由多项动态 tools 构成，或已有 MCP 服务需要接入 | 管理员发现并审批工具名、schema digest 及托管资产声明摘要；智能体只绑定已审批工具；名称、schema 或托管资产声明变化后停止暴露，等待重新审批 |
| Multica 原生 provider | Multica 服务端注册的版本化领域 tool schema | 需要访问资产、创建平台任务或写入 Multica 资产草稿的产品能力 | 平台维护实现与 schema；workspace 策略控制可用性；智能体绑定具体能力和 tools |

Skills 可与能力包并用，说明何时调用及如何完成流程；Skill 本身不执行操作，也不授予权限。MCP transport 适合已有 MCP server 或多工具服务，agent-trigger hook 适合声明式单操作。外部能力不得绕过 Multica 的 workspace 身份、Plugin scope、资产权限和审计边界。

### 安装、绑定与运行时加载

安装和智能体绑定是两个独立授权步骤。工作区管理员安装 Plugin，审阅 manifest 和 endpoint，授予所需 scopes，并审批 MCP transport 的具体 tools。具备智能体配置权限的成员在 AI 团队工作台的智能体“扩展能力”中选择要绑定的 tools。MCP 审批列表展示工具描述、schema digest、托管资产 scopes、资源参数、同步或异步语义、结果类型及轮询依赖；扩展能力绑定列表展示能力名称、来源类型、版本、tool 描述和 schema digest。异步 Plugin 若需轮询，管理员须手动同时绑定 `multica_get_data_operation`；扩展能力页提示缺失依赖，服务端拒绝保存或停用必需的轮询工具。禁用或卸载 Plugin 时关联绑定立即不可用。

首期运行时接入范围限定为 Native Harness。其他 agent runtime 只有在实现相同的工具清单、调用代理和撤权校验适配后，才可复用这些绑定；UI 不应把尚不支持的 runtime 显示为可用。

在智能体详情的现有能力分区增加“扩展能力”列表和添加入口，供用户选择任意已安装能力。列表支持查看、启用、停用、移除和重新授权；已绑定的工具可与现有 Skills、MCP 配置并列展示。Plugin 安装、scope 管理继续留在工作区 Plugin 管理界面。创建/编辑智能体可复用同一选择器。

首次领取运行时按智能体绑定筛选 Plugin hook、MCP 和 Multica 原生数据工具，保存不可变执行快照。调整仍保留工具的绑定时，新工具列表从下一次运行生效。停用或移除整个绑定，以及工作区撤回安装授权、scope 或 MCP 审批时，撤权代数递增，服务端立即拒绝旧快照的对应调用。取消最后一个工具等同移除整个绑定。扩展能力界面显示这两个生效时点。

快照固定安装、Plugin 版本和 manifest digest、hook 或 MCP contribution、工具名称、schema digest、scopes、绑定 revision 和撤权代数。快照中的工具、端点与安装授权来自同一安装记录。Plugin 升级后，新运行须使用重新确认的绑定。已启动运行使用快照规定的端点与调用契约，并复核实时授权。Plugin MCP 在启动、列出工具和转发调用前核对远端 schema。平台原生 provider 变更时复核当前契约摘要。

保存绑定时比对配置页审阅的安装版本、manifest digest 和选中工具的 schema digest。MCP 审批提交比对发现工具时读取的安装版本、manifest digest、授权代数、选中工具的 schema digest 及托管资产声明摘要，并在数据库更新时再次校验安装和授权代数。任一内容在确认期间变化均返回冲突，由配置者重新发现并审阅后确认。

能力快照按 AgentTask 持久化一份。`data_operation_run`、`annotation_task` 和 `dataset_release_candidate` 在创建时保存实际发起的 AgentTask 和快照 ID。新运行重试同一创建请求时，原记录保留首次创建来源。返工后准备的新候选记录该次准备操作的发起来源。Plugin 凭据由现有 secret 存储保管。

### Native Harness 的工具加载与调用

Native Harness 经 MCP `tools/list` 与 `tools/call` 使用能力。守护进程暴露本次运行快照中的工具。原生数据工具由服务端校验 `task_token`、智能体、绑定、成员和业务资源权限。外部 Plugin 调用经守护进程运行身份校验，并复核安装、快照条目和 scopes。模型可以提交业务资源 ID 或 `assignee_id`，服务端校验它们的工作区归属。工作区和智能体运行由认证上下文确定，对象存储 key 和宿主路径由平台管理。

调用链如下。

```text
Plugin 安装与 workspace scope 授权
  -> 在 MCP transport 场景审批 tool 名称与 schema digest
  -> 在 AI 团队工作台将 capability/tool 绑定到目标 agent
  -> claim 时生成该次运行的授权快照
  -> Native Harness tools/list 按快照加载扩展能力
  -> tools/call 经服务端代理，二次校验快照、scope 与业务权限
  -> 固定-schema hook / MCP server / Multica 原生 provider 执行
  -> 返回有界结果或持久任务 ID，写入业务运行及统一持久工具调用审计
```

接入实现由四个部分组成。

1. **能力目录与 manifest 校验**：解析安装版本声明，校验 tool schema、scope、transport 和 endpoint；MCP tool 继续采用名称及 schema digest pinning。安装或升级不能静默扩大 agent 可调用集合。
2. **agent binding API 与 UI**：为指定 agent 添加、更新、停用和移除 capability/tool binding。服务端确认调用者有配置权，目标 installation 属于当前 workspace，且 tools 已获 workspace 管理员批准。
3. **运行快照与调用 broker**：在 claim 时构造不可变快照，通过既有 agent hook/MCP broker 传入 Native Harness。运行时服务端调用必须校验快照与当前撤销状态，不信任只由 daemon 隐藏工具。
4. **能力实现与审计**：Native 数据工具、agent-trigger HTTP hook 和 Plugin MCP 每次调用持久记录智能体、发起成员、授权主体、AgentTask、能力快照、安装版本、工具及 schema digest、输入摘要、结果摘要、错误分类和时延。不得持久化原始参数、响应正文或凭据。独立的 `agent_tool_invocation_audit` 保存这些记录；现有 `plugin_invocation` 继续作为有 TTL 的运维遥测，MCP broker 日志也不替代持久审计。审计记录随工作区删除清理。外部 Plugin 走现有签名 hook 或 MCP transport。平台原生能力走领域接口。

普通 HTTP hook 由 Multica 服务端签名并发送。普通 MCP 工具由守护进程 broker 转发，服务端在每次调用前校验快照和实时授权。两种方式已支持绑定和调用。声明 `managed_assets` 的 HTTP hook 和通过 MCP `tools/list` metadata 声明托管资产的工具，均可创建托管运行、传递运行 grant 并使用资产传输 API。MCP broker 在创建运行前核验远端工具契约及实时绑定。

资产目录查询是 Native Harness 的基础只读能力，按发起成员的工作区资产读取权限核权。资产详情中的处理运行也按发起成员筛选。处理运行查询和控制要求该运行的创建者或工作区 owner/admin 权限。原生处理和标注工具还要求绑定授权。预览遵守计算配额。标注候选由任务创建者或工作区 owner/admin 人工审核，发布由工作区 owner/admin 在资产详情页确认。

一次典型调用顺序如下。

```text
tools/list
  -> multica_search_assets / multica_get_asset
  -> multica_preview_data_operation
  -> multica_start_data_operation { asset_id, asset_version_id, file_ids?, operation, options?, idempotency_key }
  <- { id, status: "queued", revision }

轮询处理进度
  -> multica_get_data_operation { operation_id }
  <- { status: "succeeded", asset_id, output_version_id?, source_version_id, report }
  -> multica_list_asset_files { asset_id, version_id, cursor? }
  <- { items: [{ id, content_type, verification_status, managed }], next_cursor }
  -> multica_create_annotation_task { asset_id, asset_version_id, file_ids, label_schema: { labels }, instructions?, idempotency_key }
  <- { id, page_url, revision }
```

上例的 `operation_id` 取自创建运行响应的 `id`。对转换任务，文件清单所用的 `version_id` 取自成功响应的 `output_version_id`。对检查任务，可根据报告选取 `source_version_id` 中的样本。创建标注时使用该版本的 `asset_version_id` 和所选条目的 `id`。标注链接使用工作区 slug。资产只读查询沿用工作区成员权限，原生处理和标注 tools 按智能体绑定授权。大样本清单使用分页获取。

### 外部 Plugin 处理托管资产

HTTP hook 和 MCP tool 的托管资产传输和运行登记已经接入同一 service。HTTP hook 使用 manifest 声明。MCP 工具使用 `tools/list` 返回的 `com.multica/managed-assets` metadata。两种 transport 均创建持久运行、传递短期 grant、使用受限来源读取、产物登记、分片上传、完成回调及取消接口。

MCP hook 的 manifest 不声明逐工具的 `managed_assets`。工具的托管资产契约来自 `tools/list` 返回的 `com.multica/managed-assets` metadata，管理员审批时固定该声明，智能体绑定快照及运行授权继续校验安装授权、工具 schema 和实时撤权状态。

#### 声明与受理

HTTP hook 和 MCP 共用一套托管资产传输契约。Plugin 按工具声明用于指定资产和版本及样本文件的参数、报告或转换产物类型，以及同步或异步执行方式。工作区安装授权和智能体绑定分别审阅这些声明。未声明托管资产的工具继续使用现有调用契约。

代理将资源参数交给 Multica。服务端校验活跃的智能体运行、能力快照、安装 scopes、当前发起成员和文件访问权限。每次托管资产调用在派发前登记持久处理运行，固定来源版本、所选文件、manifest digest、发起 AgentTask、能力快照、安装版本及工具契约摘要。相同发起成员以同一幂等键和同一请求重试时返回既有运行，参数或工具契约不同则返回冲突。运行记录标明执行方，平台 worker 仅领取原生运行。

#### 派发与资产传输

短期传输凭据绑定处理运行，由签名 HTTP hook 请求或连接到获批端点的 MCP broker 交给 Plugin。凭据随调用上下文传递，并与模型提交的工具参数、模型可见结果分离。Plugin 通过托管资产接口读取固定范围内的文件。转换工具的输出草稿由平台在同一资产下登记，并与运行原子关联。平台为草稿设置上传范围和配额，Plugin 使用现有的分片上传及封存机制提交产物。

托管资产 API 使用独立的 `mdat_` 短期运行 grant，不接受 Plugin 安装 token 或通用调用 token。每个请求都复核该运行绑定工具所需的全部 scopes；端点本身还会按读取或输出操作施加对应 scope。报告型工具只需 `assets:dataset_read`，完成报告和取消运行不额外要求 `assets:dataset_output`。

同步工具须在代理调用期限内提交结果。异步工具确认受理后继续执行，智能体获得运行 ID。需要智能体轮询时，必须同时绑定 `multica_get_data_operation`。扩展能力页提示缺失依赖，服务端在绑定变更时校验依赖。派发结果不明确时，运行保留至执行期限，调用方用原 ID 查询或用原幂等键重试受理请求。Plugin 以运行 ID 去重。平台将到期且未完成的运行标记为失败，并在同一事务中解除输出对象收据、登记延迟清理。取消运行也执行相同回收流程。未完成上传由资产回收账本处理。

#### 完成、取消与续期

报告工具提交有界报告。转换工具需完成所有文件上传并提交完整清单。平台核验大小、SHA-256 和托管收据后，登记来源关系并将运行置为 `succeeded`。成功且当前已核验的转换草稿可继续处理或用于站内标注。候选版本的人工审核和资产发布继续走 Multica 的现有流程。

原智能体运行结束后，Plugin 仍可在已受理处理运行的有效期内续期。每次传输、续期及产物提交均复核当前安装授权、能力撤权状态、授权主体、固定资源范围和处理运行状态。取消与最终提交使用运行状态和 revision 防止并发覆盖，取消或撤权后停止发放凭据并拒绝新的传输及产物提交。外部运行首期支持查询与取消，暂停和恢复随 Plugin 控制协议接入。

## 处理操作约束

### 解压

- 首期每次处理一个 ZIP。来源版本仅含一个 ZIP 文件时可省略 `file_ids`。其他版本须指定一个经过核验的 ZIP 文件 ID。
- 拒绝绝对路径、`..`、重复规范化路径、符号链接和特殊文件。
- 限制压缩文件大小、总解压字节数、文件数、单文件大小、路径长度、解压比、耗时和并行度。
- 解压到新草稿的私有 staging 前缀，不写入宿主任意目录。逐项记录源归档哈希、输出路径、大小和 SHA-256。
- 超预算或校验失败时将任务标记为可解释失败，清理未引用的 staging 数据，不改变源版本。

### 视频抽帧

- 使用部署镜像内固定路径和受控参数运行 FFmpeg，不允许用户或模型指定可执行文件、滤镜表达式或 shell 参数。部署镜像固定到 Debian Bookworm 的 FFmpeg `7:5.1.9-0+deb12u1`；输出清单记录运行时版本。
- 首期提供固定时间间隔抽帧。默认间隔为 1 秒、格式为 JPEG、最大尺寸为 1920×1080、最多 900 帧、总像素预算 20 亿。参数可将间隔设为 0.1–3600 秒、格式设为 JPEG/PNG、宽高上限设为 64–4096，帧数硬上限为 900、总像素硬上限为 20 亿。
- 单个视频最大 2 GiB，时长不超过 4 小时，输入分辨率不超过 1 亿像素。单个 FFmpeg 进程最长运行 20 分钟，单任务最长运行 2 小时。输出保持实际尺寸，不放大低分辨率源帧。
- 解析媒体时限制时长、分辨率、流数量和解码资源。媒体损坏或时间戳不可信时产生逐文件错误，不影响其他输入的来源数据。
- 每帧使用可复现的相对路径，并生成包含输入哈希、帧序号、时间戳、原始尺寸、输出尺寸和 FFmpeg 版本的处理清单。
- 帧图片和处理清单托管在新的草稿版本中，通过 `derived_from` 回溯到保留源视频的输入版本。

### 数据清洗

- 当前 `clean` 使用固定规则生成图片解码、尺寸和重复内容报告。智能体可根据报告从源版本选择待标注的文件 ID。标注覆盖率、标签和几何由标注校验工具检查。
- 预览给出选中的源文件、规模、处理上限和预警。按自定义规则剔除样本、生成去重版本或重新划分属于转换操作，产物登记为新草稿版本。外部 Plugin 的首个验收用例可使用自研去重规则生成新版数据。
- AI 可帮助解释报告和建议规则，但不替代服务端校验器，不得把模型判断直接记作验证通过或人工审核通过。
- 可配置清洗实现时记录规则版本、参数和输入清单摘要，供重放和审计使用。

## 与资产管理的集成

资产库仍是数据的权威目录、版本历史、文件清单、发布状态和血缘来源。处理及标注子系统管理的是长时任务和样本协作状态，不复制一套资产列表或资产发布状态。

| 场景 | 资产库中的表达 |
| --- | --- |
| 处理源 | 具体 dataset asset ID、version ID 和 manifest digest |
| 原生和 Plugin 转换结果 | 同一 dataset asset 下的新草稿版本，通过版本关系记录输入版本和处理运行 |
| 标注批次 | asset version、样本 file ID/hash、标注任务 ID 和不可变结果快照的受限引用 |
| 标注产物 | 新 draft version 中托管的 ZIP 包，包含媒体和记录标签、样本及提交摘要的标注清单。候选记录关联独立持久化的校验报告 |
| 人工审核 | 对精确结果快照摘要记录审核人、时间、结论和返工链；不得从 AI 运行状态推导 |
| 发布 | 使用现有资产发布状态和 owner/admin 权限，保留发布审计 |
| 可追溯性 | `derived_from` 版本关系、来源运行 ID、固定输入摘要、操作参数摘要及标注任务 ID |

资产继续分别记录 `publication_status`、`verification_status` 和 `review_status`。标注产物的发布顺序为“提交样本 → 校验 → 创建并冻结候选草稿及 manifest → 人工审核并签收候选摘要 → 资产管理员发布”。候选记录保存候选审核结论，`asset_version.review_status` 同步该结论，供现有资产页面展示和筛选。以下状态在同一事务中更新，并绑定候选 manifest digest 与标注提交摘要。

| 审核事件 | 候选版本状态 | 资产版本审核状态 | 标注任务状态 |
| --- | --- | --- | --- |
| 准备候选完成 | `pending_review` | `pending` | `in_review` |
| 人工批准 | `approved` | `approved` | `accepted` |
| 审核中要求返工 | `changes_requested` | `rejected` | `changes_requested` |

任务已提交且尚未生成待审核候选时，创建者或工作区 owner/admin 也可以退回指定样本。在该情况下只更新任务、样本和返工记录。上传核验、候选审核、资产发布和训练许可各自留存业务记录。

对 `dataset_release_candidate` 管理的标注产物，现有发布端点须验证候选已获批、`asset_version.review_status=approved`、冻结 revision 和 manifest digest 一致，且文件均有托管对象收据。候选在准备完成后冻结。返工或产物变化需创建新候选并重新审核。纯预处理产物在运行成功后属于普通资产草稿，沿用资产管理的目录发布规则。版本发布后保持不可变。

## 持久化与接口草图

新表遵循仓库数据库规则，不添加外键或级联删除。版本、workspace 和 member 的关系由服务层校验，并在删除 workspace/资产时显式清理。

### `agent_capability_binding`

保存 agent 到能力包具体工具的授权关系，建议包含 workspace ID、agent ID、provider 类型、Plugin installation ID 或原生 provider key、capability key、tool allowlist、schema digest、Plugin version/manifest digest、必要 scopes 的引用、绑定状态、配置引用、绑定 revision、撤权代数、移除时间、创建/更新成员及时间戳。不得把 Plugin 密钥或凭据复制到此表。更新与删除需校验 agent 和安装记录属于同一 workspace。

每个 AgentTask 在 claim 时保存不可变的 capability execution snapshot。该快照固定本次运行可见的能力配置，保存绑定 ID 和 revision、provider 和安装、版本摘要、工具名称、schema digest，以及绑定和安装级撤权代数。快照本身不构成永久授权。每次调用仍按[运行时加载规则](#安装绑定与运行时加载)复核当前绑定、安装和撤权代数，撤权后旧快照不能继续调用。快照需能按 task ID 查询，索引按工作区、智能体和安装的查询需求设计，并遵守 concurrent index 迁移规则。

### `agent_capability_execution_snapshot`

保存 AgentTask ID、工作区、智能体、运行时、快照 revision/digest、能力条目 JSON、绑定及安装的撤权代数和创建时间。调用代理以 AgentTask ID 读取不可变快照。后续 AgentTask 查询或控制既有处理运行时，使用自己的当前快照，并校验成员及资源权限。

### `data_operation_run`

记录工作区、授权成员及 AgentTask、能力快照、幂等键、操作类型、状态、固定输入版本及 manifest digest、规范化参数 JSON、参数摘要、输出版本、进度、尝试数、租约、取消标记、错误分类、报告和时间戳。外部运行还需固定 Plugin 安装、版本、工具契约、输入文件范围及执行期限。任务与人工发起来源通过 AgentTask 回溯。

Native worker 的服务身份由数据处理运行 ID 和当前租约限定，访问前复核运行仍在执行、未取消或暂停，并核验已固定的来源版本、文件摘要和输出草稿。Plugin HTTP hook 和 MCP 的传输身份由短期托管资产 grant 限定，每次访问复核运行状态、文件授权范围、能力快照和实时撤权。任务受理后成员离开工作区不影响这两种执行路径；查询、暂停、恢复及取消仍由当前请求者的身份和权限决定。标注任务取消由创建者或 workspace owner/admin 发起，并同时阻止后续领取、草稿保存、提交和候选准备。

任务创建时以事务写入运行记录和固定输入快照。纯检查任务只保存报告，成功响应中的 `output_version_id` 为空。转换完成后，worker 将输出文件写入私有 staging，记录来源 manifest、操作、参数摘要、处理器版本、文件清单、对象 key、大小和 SHA-256。目标草稿及文件声明与 `output_version_id` 在同一事务登记。租约重领后，worker 核验 staging 并恢复上传。staging 校验失败时会重新执行转换。上传按确定性文件 ID、路径和 upload session 复用已完成文件。托管收据和完整清单一致后，运行转为 `succeeded`，资产接口才开放产物草稿的编辑和发布。

### `dataset_release_candidate`

候选准备时固定 asset version ID、草稿 revision、标注任务 ID、准备请求的任务 revision、提交快照摘要和校验报告 ID。产物经托管对象核验后记录 manifest digest，冻结草稿并将候选转为 `pending_review`。候选有独立 revision 用于审核并发控制。审核使用候选固定的报告并复核源版本及提交快照。同一准备 revision 的重试可返回已有候选。返工使旧候选不可发布，新提交对应新的候选记录和草稿版本。人工审核在同一事务更新候选、标注任务及资产版本的审核状态。发布前复核冻结 revision、manifest digest 和托管收据，发布后的 revision 写入候选记录。

### `annotation_release_preparation`

保存候选准备运行 ID、工作区、标注任务及 revision、授权成员、AgentTask 和能力快照、来源 manifest digest、提交快照摘要、校验报告、状态、进度、ZIP 检查点的对象存储/对象键/大小/SHA-256、尝试次数、租约和完成的候选 ID。创建 ID 由任务 revision 和固定快照确定，重复请求返回同一运行。worker 领取时持有短租约并定期续租，文件读取及目标草稿上传前复核租约、任务 revision 和任务状态。租约失效或任务撤销后，worker 取消当前处理，避免旧执行继续传输。运行成功后候选记录保存实际发起来源。

### `annotation_task`、`annotation_task_item` 与 `annotation_submission`

- `annotation_task` 保存工作区、来源 asset/version、来源 manifest、标签 schema、标注说明、创建者、assignee、状态和 revision。
- `annotation_task_item` 固定 file ID、路径快照、内容哈希、序号、领取者和工作状态。样本文件名不作为授权凭证。
- `annotation_submission` 保存任务和样本 ID、提交 revision、提交者、序列化标注、内容摘要和提交时间。提交快照不可变。校验报告独立存储，通过快照摘要关联。
- 审核记录保存被审核快照摘要、对应候选 ID、审核人、结论、理由和时间。返工记录列出被退回的样本及其提交 revision。候选如已存在，审核中返工会使该候选不可发布，并保留审核记录。发起返工时在同一事务中将任务设为 `changes_requested` 并重开选定样本，清除领取者、以最近一次提交作为新草稿并递增草稿 revision。首次再次领取样本时任务转为 `in_progress`。新提交创建新的 submission revision，旧提交保持不可变。所有必需样本再次提交后回到 `submitted`，再校验并准备新候选版本。

任务数据经 workspace membership 和具体任务授权读取。样本图片通过标注任务内容端点读取，该端点同时校验任务访问权、样本归属、托管收据和固定 SHA-256。准备候选版本时会再次核验完整源 manifest 和对象收据。不要把内部对象 key 或其他 workspace 的路径暴露给智能体。审核及返工权限为任务创建者或 workspace owner/admin，任务 assignee 不因执行标注而自动获得审核权。

### 端点草图

路径省略鉴权细节。创建处理运行和标注任务使用幂等键。控制、草稿保存、提交及候选准备和审核使用对应记录的预期 revision。校验端点每次执行生成独立报告。前端用 Zod schema 解析响应。

```text
GET    /api/workspaces/{wsId}/capability-catalog
GET    /api/agents/{agentId}/capabilities
PUT    /api/agents/{agentId}/capabilities
PUT    /api/agents/{agentId}/capabilities/{bindingId}/enabled
DELETE /api/agents/{agentId}/capabilities/{bindingId}
GET    /api/agents/{agentId}/tool-invocations?cursor={cursor}&limit={limit}

GET    /api/workspaces/{wsId}/assets
GET    /api/workspaces/{wsId}/assets/{assetId}
GET    /api/workspaces/{wsId}/assets/{assetId}/versions
GET    /api/workspaces/{wsId}/assets/{assetId}/versions/{versionId}
GET    /api/workspaces/{wsId}/assets/{assetId}/versions/{versionId}/files
GET    /api/workspaces/{wsId}/assets/{assetId}/lineage

POST   /api/workspaces/{wsId}/data-operations/preview
POST   /api/workspaces/{wsId}/data-operations
GET    /api/workspaces/{wsId}/data-operations/{runId}
POST   /api/workspaces/{wsId}/data-operations/{runId}/pause
POST   /api/workspaces/{wsId}/data-operations/{runId}/resume
POST   /api/workspaces/{wsId}/data-operations/{runId}/cancel

POST   /api/workspaces/{wsId}/annotation-tasks
GET    /api/workspaces/{wsId}/annotation-tasks/{taskId}  # includes release_preparation when one exists
POST   /api/workspaces/{wsId}/annotation-tasks/{taskId}/claim  { expected_revision }
POST   /api/workspaces/{wsId}/annotation-tasks/{taskId}/cancel { expected_revision }
GET    /api/workspaces/{wsId}/annotation-tasks/{taskId}/items/{itemId}
GET    /api/workspaces/{wsId}/annotation-tasks/{taskId}/items/{itemId}/content
PUT    /api/workspaces/{wsId}/annotation-tasks/{taskId}/items/{itemId}/draft
POST   /api/workspaces/{wsId}/annotation-tasks/{taskId}/items/{itemId}/submit
POST   /api/workspaces/{wsId}/annotation-tasks/{taskId}/validate
POST   /api/workspaces/{wsId}/annotation-tasks/{taskId}/prepare-release { expected_revision, retry_key? }
GET    /api/workspaces/{wsId}/annotation-tasks/{taskId}/release-candidate
GET    /api/workspaces/{wsId}/annotation-tasks/{taskId}/review-items
POST   /api/workspaces/{wsId}/annotation-tasks/{taskId}/request-changes
POST   /api/workspaces/{wsId}/release-candidates/{candidateId}/review
```

不需要将所有端点逐一暴露为 Native tools。智能体使用少数稳定 tools，业务 API 处理样本分页、协作者 autosave 和浏览器交互。

## 状态模型

处理运行状态建议为 `queued`、`running`、`paused`、`succeeded`、`failed`、`cancelled`。进度包含阶段名、完成项、总项（未知时为空）、字节量及最新处理游标。检查类任务完成后只返回报告；转换类任务只有在输出版本的文件清单及对象收据全部核验后才能成功。完整处理产物作为私有 staging checkpoint 持久化，重试先验证 checkpoint 后恢复上传；转换阶段中途失败仍会从头执行转换。

标注任务目标状态模型为 `open`、`in_progress`、`submitted`、`in_review`、`changes_requested`、`accepted`、`cancelled`、`failed`。服务端实现了主流程、取消状态转换，以及来源版本清单或固定样本文件发生不可恢复变化时的任务失败转换。首次领取样本时由 `open` 转为 `in_progress`，全部必需样本提交后转为 `submitted`，候选准备完成后进入 `in_review`。任务处于 `submitted` 或 `in_review` 时可人工发起返工，任务进入 `changes_requested` 并在同一事务中重开指定样本。首次再次领取后转回 `in_progress`。所有必需样本再次提交后回到 `submitted`，再校验并准备新候选版本。人工批准候选时任务转为 `accepted`。创建者或 workspace owner/admin 可按当前 revision 取消 `open`、`in_progress`、`submitted`、`in_review` 或 `changes_requested` 任务，取消同时使 `preparing` 或 `pending_review` 候选失效。源数据失效时，服务端在同一事务中将任务置为 `failed`，使未完成候选失效、拒绝候选资产版本并记录事件。服务端按权限、revision 和样本进度校验状态转换。

候选准备运行的状态为 `queued`、`running`、`succeeded` 和 `failed`。worker 先完成候选文件上传、托管收据核验并冻结候选，再将准备运行标记为 `succeeded`；任务查询在准备运行成功后返回候选详情。准备运行的进度对任务查询可见。租约过期后可重新领取，失败达到自动重试上限后记录稳定错误码。对仍处于 `submitted` 的任务，调用方可为 `multica_prepare_dataset_release` 提供新的 `retry_key`，创建独立且可审计的准备运行；相同 key 的请求幂等返回同一运行，只有最近一次准备运行已失败时才接受新的 key。重试沿用相同的提交快照和确定性候选 ID，并校验现有检查点及上传收据后继续。

候选版本的状态模型为 `preparing`、`pending_review`、`approved`、`changes_requested`、`invalidated` 和 `published`。准备过程中或待审核的候选被取消任务时转为 `invalidated`，返工时转为 `changes_requested`，这两种状态均不可发布。人工批准后候选为 `approved`，现有资产发布操作成功后才转为 `published`。资产版本的 `review_status` 只表达审核结论，不镜像候选的完整生命周期；审核结论和候选状态的对应转换须在服务端同一事务中完成。`published` 由资产发布状态表达。

资产发布状态仍使用现有资产模式。`accepted` 仅表示指定标注快照通过人工审核，不自动发布。`verified` 只由完整文件和托管对象 manifest 核验产生。

## 安全、可靠性与容量

- 模型通过工具取得文件元数据、有界摘要和报告，标注人员在工作区标注页查看授权样本。
- 操作类型使用 allowlist，参数用严格 schema 校验，拒绝未知字段、路径参数、shell、任意 URL 和不受限滤镜。
- 处理器使用无特权 worker 身份、独立临时目录/对象前缀和资源配额。任务取消后回收未引用 staging，已封存数据由资产回收账本处理。
- 每次处理和标注均使用固定的输入文件 ID 和 manifest digest。源草稿后续发生变更时，服务端按原快照检查并报告冲突。产物写入核验文件 ID、草稿 revision 和文件摘要。
- 上传/封存、运行状态和资产草稿登记要考虑中断窗口。外部对象操作不可假设与 PostgreSQL 事务原子提交，需用幂等 upload session、租约和可恢复收据协调。
- 工具错误返回稳定错误码和可重试性，不返回凭据、对象 key、宿主路径、完整签名 URL 或内部堆栈。
- 对压缩炸弹、恶意图片/视频、伪造媒体元数据、极端尺寸、超长路径、重复归档项和格式解析器资源耗尽设置配额及测试样本。
- 保留处理审计和标注提交快照。删除工作区或资产时在应用层确认依赖、关闭运行和清理子记录，不依赖数据库 cascade。

工作区删除时，排队或暂停的数据处理运行转为取消，正在执行的原生运行收到取消请求。工作区删除提交后清理已完成的运行记录。原生 worker 在收尾时清理所属工作区已删除的运行记录。外部运行需由平台撤销传输资格并清理运行及未提交产物，清理由平台自己的回收流程负责。

## 交付顺序

### 阶段一：标注页服务端任务模式（主体已实现）

已实现服务端标注任务、固定样本读取、领取、云端草稿、revision 冲突、不可变提交快照、持久化校验报告、任务取消、源数据不可恢复变化时的任务失败转换、持久候选准备运行，以及从 `?task={taskId}` 打开的 Web/Desktop 共用标注页。首期样本限定为已核验并托管的 PNG、JPEG 或 WebP 图片，单张不超过 20 MiB；分配采用人工指定或自领取，不做自动派发。无任务入口仍保留本地临时标注能力。

验收重点：两个成员按权限访问同一任务；刷新或换设备后恢复草稿；并发冲突明确；提交快照不可静默覆盖；访问被撤销后不能继续读取样本。Playwright 已覆盖合成托管图片、任务链接、领取、提交、候选审核、另一成员处理返工样本及资产发布。PostgreSQL 集成测试已在候选上传阶段阻塞 worker，并通过任务 API 验证运行状态和已完成样本进度可读取。能力绑定和审计查询浏览器流程已由阶段三覆盖。

### 阶段二：资产驱动的数据处理任务（主体已实现）

已实现持久运行、幂等创建、状态控制、固定输入版本及清单校验、文件检查、图片解码检查、受限 ZIP 解压、固定参数视频抽帧和启动前预览。转换产物在上传前写入私有 staging，重试可从完整检查点续传。转换中途崩溃会从头执行转换。生成 ZIP 的集成测试覆盖上传期间的资产发布拦截，生成 MP4 的抽帧测试已在与部署配置一致的 FFmpeg 版本上通过。

验收重点：源数据字节与版本不变；重复 tool 调用返回同一运行；输出 manifest digest 与托管对象读回一致；恶意归档、损坏视频和超预算输入得到可解释失败且不会写出越界路径；worker 在处理完成后或上传中退出时，租约重领能够核验 staging 并完成上传。过期 staging 回收及活动资产收据保护已通过 PostgreSQL 集成测试。

### 阶段三：能力包与智能体授权闭环（进行中）

已实现智能体能力绑定、Multica 原生能力目录、Native Harness 工具筛选、不可变能力配置快照和调用时撤权复核。隔离 PostgreSQL 测试覆盖 HTTP hook 和 MCP 绑定、停用再启用后的旧快照撤权、已撤回的 MCP 审批不会进入新快照，以及跨运行重试保留首次创建来源。使用生成 ZIP 验证了解压、站内标注、人工返工、重新审批、资产发布和血缘追踪，以及在转换成功前阻止下游使用产物。测试还覆盖共享运行按发起成员核权，资产详情按相同权限筛选处理运行，Plugin MCP 在列出工具后发生 schema 变更时拒绝转发，以及 MCP 审批基于过期授权代数重放时返回冲突。HTTP hook 和 MCP 的外部托管资产接入协议及服务端 grant/传输接口已实现。MCP broker 测试覆盖 metadata pinning、工具调用前的 schema/授权复核、向远端工具注入 grant、远端工具使用 grant 读取授权端点，以及成功返回后的运行完成回调。handler 的 PostgreSQL/HTTP 集成测试覆盖 MCP 工具发现和审批、能力绑定及快照、服务端创建 grant、远端 MCP 工具读取托管源文件、上传转换产物、核验输出 manifest 和对象收据、运行取消或能力撤权后拒绝继续传输，以及完成数据库运行。HTTP hook 集成测试也覆盖取消或撤权后的传输拒绝。智能体扩展能力页已提供持久工具调用审计的分页查询。Playwright 已覆盖原生能力绑定、停用、启用、移除，以及审计空状态、有记录展示和分页。标注任务领取、提交、候选审核和资产发布浏览器流程已通过。外部 Plugin 的安装、真实 MCP 工具发现与审批及 Native 智能体绑定浏览器流程已通过，托管资产执行及传输由服务端集成测试覆盖。

Playwright 已通过外部 Plugin 浏览器验收，覆盖工作区上传发布、scope 审阅安装、真实 MCP 工具发现与审批，以及将工具绑定到 Native 智能体。测试使用本地 HTTPS MCP fixture，API 环境设置 `FF_PLUGINS_V1=true`、`MULTICA_PLUGIN_DEV_ORIGINS` 和 `MULTICA_PLUGIN_DEV_CA`；Playwright 进程通过 `MULTICA_PLUGIN_DEV_CA` 与 `MULTICA_PLUGIN_TEST_TLS_KEY` 使用相同证书。

验收重点

- 仅加载当前运行获授权的工具。普通配置编辑在新运行生效，撤权后旧快照的调用被拒绝。MCP 远端 schema 在 `tools/list` 后发生变化时，`tools/call` 不应继续转发。安装版本或工具 schema 在绑定确认期间变化时，拒绝过期绑定；审批记录在确认期间变化时，拒绝过期审批提交。
- HTTP hook 与 MCP 的托管资产服务端往返已有 PostgreSQL/HTTP 集成测试。浏览器验收覆盖外部 Plugin 安装、MCP 工具审批和智能体绑定；托管资产调用的文件传输、产物上传、取消与撤权仍由服务端集成测试覆盖。
- 实际发起成员与运行时所有者不同时，按发起成员权限受理托管资产操作，审计可区分两种身份。拒绝跨工作区和超出已授权文件范围的访问。
- HTTP hook 和 MCP 均已通过受限 grant 读取、产物上传核验、完成运行及取消/撤权后的传输拒绝。MCP 还覆盖工具发现与审批、schema 授权、对象收据和真实源文件读回，broker 有 grant 注入与完成回调测试。
- PostgreSQL 集成测试验证发起成员离开工作区后，Native 解压 worker 和 Plugin HTTP/MCP 托管资产传输仍可完成；取消或撤权后，Plugin grant 的后续访问被拒绝。
- 原生和外部转换运行成功后才能将产物用于下一次处理或标注。最后一个文件已封存但运行仍处于 `running`、`paused`、`failed` 或 `cancelled` 的草稿须拒绝作为输入。
- 通过浏览器验证任务链接、领取、提交、返工、审核及资产发布。过期 revision、变化的源摘要、遗漏样本、无效标签和未完成审核须阻止相应步骤。发布后的筛选、下载、训练授权和来源血缘沿用资产管理记录。

## 测试策略

- 核心逻辑测试处理参数归一化、确定性清单摘要、解压路径和资源限制、抽帧命名、数据质量规则、状态转换、幂等键及 revision 冲突。
- Go 服务测试覆盖 workspace 隔离、角色权限、租约过期、取消/重试、对象收据、资产版本和审计一致性。新增迁移按项目要求提供双向版本，索引采用独立 concurrent migration。
- API schema 测试覆盖字段缺失、未知状态、超限响应和旧客户端兼容。
- Web/Views 测试覆盖任务路由、授权文件打开、autosave、并发冲突、提交快照、返工及 Web/Desktop 共享行为。
- Playwright 使用生成的图片、视频和归档文件跑完整流程，不访问真实业务数据或外部平台。
- 端到端测试验证原始资产、处理草稿、标注快照、审核记录和最终发布版本的摘要及血缘一一对应。
- 不运行真实智能体账户或生产数据上的处理测试，除非另有明确授权。

## 运行配置与容量验收

当前 staging 对象的默认到期回收时间为 30 天，过期回收及活动资产收据保护已有集成测试。数据处理和候选准备共用 `MULTICA_DATASET_WORKER_CONCURRENCY` 数据库协调上限，Harness 默认设为 2，适配后端 2 CPU/2 GiB；Helm 和通用 self-host 默认设为 1，适配 Helm 后端 1 CPU/1 GiB。并发值限定为 1–32，必须通过目标部署资源下的负载测试后再提高。标注发布集成测试在 2 CPU/2 GiB 容器中通过，未发生 OOM；该冒烟场景不构成并发容量验证。目标部署 profile 的专项负载验证仍待完成，单任务与工作区配额也需结合测量结果复核。数据处理运行已支持持久运行和完整 staging 检查点续传。候选准备将完整 ZIP 写入私有对象 staging，并在准备记录中保存对象存储、对象键、大小和 SHA-256。租约重领后先读回并校验 ZIP 检查点，再继续资产上传。staging 对象纳入 30 天到期清理账本。
