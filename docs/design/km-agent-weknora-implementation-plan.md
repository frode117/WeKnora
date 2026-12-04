# KM Agent 基于 WeKnora 的改造与实现方案

状态：V2.1 草案（新增 §8 二次开发与升级策略）（已纳入已确认的外部系统信息，部分结论待 POC 验证）。日期：2026-12-02。
输入：《KM Agent 需求评估文档 V1.0》《KM Agent 技术实施设计说明书 V1.0》、原始需求清单（Randy / haofan / Simon / Yumi / Becky / 情境 1、2）、本仓库当前代码（含 `docs/docmost-connector-*.md`）、2026-12-02 的开发实例验证结果。

标注说明：**[已核对]** 来自阅读本仓库代码；**[已验证]** 来自实际运行；**[待验证]** 需要 POC 实测，不能当作事实。

## 0. 已确认的外部条件

| 项 | 已确认内容 | 对方案的影响 |
|---|---|---|
| Docmost | 版本 v0.98.0，**Community license** | 没有企业版 REST API 与 API Key 签发。只能用服务账号邮箱 + 密码登录调用 Docmost 自身的 REST 接口。现有 connector 就是这条路径，已在 0.98 上实测（见 §4.1） |
| NAS | 协议为 **SFTP** | 新增 `sftp` connector；SMB / NFS 不在范围内 |
| 邮件 | 公司内网自建的 **Outlook 服务**（按内网自建推断为 Exchange Server，**[待确认]**） | 不能用 Microsoft Graph（那是云端服务）。可选协议为 IMAP 或 EWS，取决于管理员开放了哪个，见 §4.4 |
| Docmost | 内网实例 `gitlab-pss.msi.com`，只下发叶子证书，未带中间证书 | 开发环境已用合并证书包处理（见 §7.3）；该证书 2027-02-03 到期 |
| 部署 | 最终部署在 DGX Spark（ARM64）；机密文档只能本地处理，LLM 只能本地部署 | 见 §7 |

## 1. 结论

1. **技术实施设计说明书 V1.0 的架构（FastAPI 业务层 + 独立 Connector + WeKnora 仅作知识引擎）对当前 WeKnora 过度设计。** WeKnora 已自带多租户、成员角色、组织级知识库共享、OIDC 登录、会话隔离、数据源框架、Agent / Skill / MCP、Wiki、记忆、审计日志和产物（artifact）。再套一层 Python 业务层会重复实现身份和权限，并产生两套事实源。
2. **推荐"WeKnora 内扩展"：** 在本仓库（Go + Vue）里补缺口，不新建 KM 业务层。只有邮件事项闭环（R7）这类强业务流程，作为 WeKnora 内的独立模块实现。
3. **Docmost 同步（R4）已基本完成，且 Community license 不构成阻碍。** 技术实施设计说明书里"必须确认 Enterprise License、否则采购"的前提不成立：现有 connector 本来就不依赖企业版 API。剩余工作是服务账号权限、权限映射和上线验收。
4. **新增开发项：** SFTP connector（P0）、Outlook 邮件接入与事项模块（P1）、Mindmap（P1）、共享问答库与"谁问过"（P1）。
5. **个人隔离与组织共享已验证可行**（§3.1.1）。
6. **ARM64 是准入项，不是开发项。** 整套镜像在 DGX Spark 上能否跑通 **[待验证]**。

## 2. 需求与现有能力对照

| 需求 | WeKnora 现状 | 缺口 | 方案 |
|---|---|---|---|
| 公司账号登录（R3） | **[已核对]** 已有 OIDC（`internal/config/config.go` 的 `OIDCAuthConfig`、`/auth/oidc/*` 路由、`LoginWithOIDC`、首次登录自动开通用户）；compose 带 `dex` 测试 profile | 只映射 username / email，无部门 / 群组信息；无 SAML | 配置接入公司 IdP；扩展 claim 映射，把部门映射到组织（§3.3） |
| 个人 / 部门隔离（R3） | **[已验证]** 每个新用户得到独立个人租户；跨租户靠组织共享，权限分 admin / editor / viewer | 知识库没有"同租户内仅本人可见"的概念 | 方案 A：个人租户 + 部门组织共享（§3） |
| Docmost 新增 / 更新 / 删除可搜（R4） | **[已验证]** `docmost` connector：全量、增量（updatedAt + 内容哈希）、删除对账、图片内联、单页失败隔离；0.98 实测 332 页 → 275 条入库、0 失败 | 页面级权限不同步；服务账号只能密码登录 | 服务账号 + Space 粒度共享（§3.4、§4.1） |
| NAS / SFTP 个人文件（R2） | **[已核对]** 仅有 Nextcloud(WebDAV)、Seafile connector | SFTP connector | 新增 `sftp` connector（§4.2） |
| 回答带来源 / 无依据拒答（R1） | **[已核对]** RAG 引用、Agent、Wiki 已有 | 引用时校验权限 | 检索只在用户可访问的知识库内进行（§3.1.1 已验证检索层） |
| 历史对话 → 个人知识 | **[已核对]** `ChatHistoryConfig` 把聊天消息索引进隐藏知识库；记忆；产物 | 无"整理成备忘文档"的一键流程 | Skill / 自定义 Agent（§4.5） |
| Mindmap（R5） | **[已核对]** 无 | 全部 | §4.3 |
| 谁问过 / 请教谁（R6） | **[已核对]** 会话按用户隔离，无跨用户问题库 | 共享问答库、相似问题、贡献者 | §4.6 |
| Email 事项追踪（R7） | **[已核对]** `ConnectorTypeIMAP` 只有元数据，未注册实现 | 邮件读取、事项、Checklist、Quiz、状态机 | §4.4 |
| GitLab（R8） | **[已核对]** 已有 `gitlab` connector | 证书信任、范围确认 | 开发环境已配证书；P1/P2 按需启用 |
| 管理 Dashboard（R9） | **[已核对]** 同步日志、`audit_log`、Langfuse profile | 统一视图 | 复用，补少量页面 |
| VS Code Copilot Chat（情境 1） | **[已核对]** 内置 MCP 端点（设置 → 发布与集成），按端点选知识库与工具；旧 `mcp-server/` 已弃用 | 无 | 用内置 MCP 端点 |
| 机密文档本地处理 | 文档解析走本地 `docreader`，模型可配置 OpenAI 兼容端点 | 无 | §7.2 |

## 3. 身份、隔离与权限（P0）

### 3.1 推荐：方案 A，个人租户 + 部门组织

- 每个 OIDC 用户首次登录自动得到自己的工作区。
- 个人 NAS 知识库、个人对话、个人产物都在个人租户内，天然只有本人可见。
- 部门共享知识（Docmost）放在一个"部门服务租户"，按 Space 建知识库，通过 `KnowledgeBaseShare` 以 `viewer` 权限共享给对应组织；用户加入组织即可检索。
- 受限项目：单独组织，成员经审批加入（已有 `OrganizationJoinRequest` 流程）。

优点：不改核心权限模型，复用跨租户共享。代价：每个用户一个租户，需要解决模型配置（§3.2）。

### 3.1.1 验证结果（2026-12-02，本机开发实例 `localhost:8080`）

- **[已验证·代码]** OIDC 首次登录走 `provisionOIDCUser` → `Register`；开通策略由 `resolveDefaultTenantMode`（`internal/handler/auth.go`）决定，默认 `create_personal`，OIDC 回调与密码注册共用。部署时必须保持 `auth.default_tenant_mode` 为默认值，设成 `tenantless` 则用户没有个人租户。
- **[已验证·运行]** 两个新用户各得到独立个人租户。
- **[已验证·运行]** 用户 B 访问用户 A 的知识库：读 / 搜索 / 改 / 删 / 列文档 / 按 ID 读文档均 403；列表不出现；伪造 `X-Tenant-ID` 为 A 被拒；A 的会话对 B 返回 404。
- **[已验证·运行]** 组织共享：加入同一组织但未共享时 B 仍 403；共享为 `viewer` 后 B 能读、能检索（命中 1 条），不能改、不能写、不能删；非成员 C 始终无权；撤销共享后 B 立即恢复 403 且检索无命中。
- **[已验证·运行]** `/knowledge-search` 对无权限的知识库不报错，返回空结果（A 自己搜同一关键词命中，作为对照）。
- **[未验证]** 聊天路径（`/knowledge-chat`、`/agent-chat`）：开发实例没有对话模型，无法做出"A 能引用、B 不能"的对照，只确认了检索层被过滤。上线前须在有 LLM 的环境补测，含 MCP 端点、Agent 的知识库工具、`knowledge_ids` / `@提及` 入参。
- **[未验证]** 真实 OIDC 登录流程（需公司 IdP；`dex` profile 可做替身），以及同一租户内多成员之间的知识库可见性（方案 A 不依赖它）。
- 测试使用了本地假的 embedding 服务（已停止）；开发库里留有 `isotest_`、`isoorg_`、`isosrch_` 前缀的测试用户和租户，待清理。

### 3.2 新租户没有 embedding 模型（已发现的阻断问题）

新租户默认没有 embedding 模型，文档解析失败，报 `model ID cannot be empty`。处理方式二选一：

1. 用 `config/builtin_models.yaml` 声明内置模型，所有租户共用（优先，**[待验证]** 是否对 OIDC 新开通的租户自动生效）；
2. 在开通用户后自动创建默认模型。

内置模型指向 DGX Spark 上的本地 embedding 服务。

### 3.3 部门与组织映射

- 公司 IdP 需要提供部门 / 群组 claim **[待确认]**；扩展 `OIDCUserInfoMapping`，登录时把用户的租户加入对应组织（角色 `viewer`）。
- 组织成员关系是**租户级**而不是用户级。方案 A 下一人一租户，所以等价于用户级；不要把多个人放进同一个租户后再期望按人隔离。
- Docmost 用户邮箱、OIDC 邮箱、WeKnora 用户邮箱应一致，用它做映射键。

### 3.4 Docmost 权限的已知限制（Community license 下）

- connector 使用一个服务账号读取；该账号可见的页面，对所有能访问该知识库的人都可检索。
- 因此访问粒度是 **Space**，不是页面。缓解：
  1. 服务账号只加入允许检索的 Space；
  2. 一个 Space 对应一个知识库、一个共享组织；
  3. 含受限页面的 Space 不入库，或拆分后单独建库；
  4. 业务 Owner 书面确认此粒度可接受。
- Space 成员变化不会自动同步到 WeKnora 组织。短期由知识管理员手工维护；可选的后续任务：用有权限的账号读取 Docmost 的 Space 成员列表并同步组织成员 **[待验证]** 该接口是否可用及所需权限。

### 3.5 权限验收（上线阻断项，写成自动化用例）

- 用户 A 无法通过任何 API、MCP 端点、Agent 工具读到用户 B 的个人知识库、会话和产物。
- 撤销共享后，检索与引用立即不可用。
- Docmost 页面删除后，对应条目被清理。
- 服务账号凭据不出现在日志、响应和 Agent 上下文中。
- 邮件正文与 Checklist 只对被分配人和授权主管可见。

### 3.6 备选：方案 B，知识库增加所有者与可见性

在 `KnowledgeBase` 增加 `owner_user_id`、`visibility`，列表、检索、MCP 工具都按可见性过滤。改动面大，且每个调用点都要 fail-closed。仅当方案 A 的租户数量或配置成本不可接受时才选。

## 4. 数据源与开发任务

### 4.1 Docmost（R4，P0，已完成，待上线验收）

**现状（Community v0.98.0）：**

- 认证：`POST /api/auth/login` 邮箱 + 密码，进程内缓存 token，401 时重登一次。Community 版没有 API Key 签发，`api_key` 字段保持预留。
- 正文：默认 `pages/info` + `format=markdown`，不需要导出权限，不写导出审计；也支持 `export`、`local` 两种模式。
- 增量：Docmost 无 `since` 参数，只能按 `updatedAt` 倒序翻页，再用内容哈希判重；有翻页上限，超限降级为全量。
- 删除：优先读回收站（需要 Space `Edit` 权限），否则退化为 24 小时一次的全量 ID 对账；单轮删除比例超过 20% 且数量 ≥ 5 时中止并告警。
- 单页失败（页面级权限 403）不阻塞整轮，游标不前进。

**上线前要做：**

1. 创建专用服务账号（如 `km-sync`），**不要启用 MFA**（connector 不支持，且 Community 版也没有该功能）。
2. 只把它加入允许检索的 Space。需要及时删除同步时给 `Edit`，否则接受 24 小时对账延迟。
3. 把 Docmost 地址加入 `SSRF_WHITELIST_EXTRA`。
4. 现网探针（design 文档 M0）：登录、spaces、sidebar、export、trash 各自返回码。
5. **版本漂移风险：** connector 调用的是 Docmost 前端使用的内部接口，不是对外承诺稳定的 API。固定 Docmost 版本；升级前先跑 connector 的契约测试和一次全量对账。
6. 确认 Community license 条款允许这种使用方式 **[待确认]**（内部接口、服务账号、自动化读取）。

### 4.2 SFTP connector（R2，P0，新增）

- 位置：`internal/datasource/connector/sftp/`，参照 `internal/datasource/CONNECTOR_IMPLEMENTATION_GUIDE.md` 与 `nextcloud` connector；需同时：在 `internal/types/datasource.go` 加类型常量、在 `internal/datasource/connector.go` 加元数据、在 `internal/container/container.go` 注册。
- 实现 `FullStreamingConnector` + `ItemFailureIsolatingConnector`，与 Nextcloud 一致。
- 配置：`host` / `port` / `username` / 私钥或密码（Credentials，加密存储）；`root_path`、include / exclude glob、最大文件大小（Settings）。
- 变更检测：路径 + size + mtime，必要时内容哈希；删除对账沿用框架游标。
- 安全：校验并固定 host key，禁止默认信任；路径规范化，拒绝 `..` 与越界符号链接；大小和类型上限；目标地址加入 `SSRF_WHITELIST_EXTRA`；凭据不进日志。
- 个人目录映射：每个用户在自己的租户里新增一个 SFTP 数据源，`root_path` 指向个人目录；NAS 侧用账号 chroot 限制目录。不需要额外的目录映射服务。
- 依赖：`golang.org/x/crypto/ssh` 与 `github.com/pkg/sftp`，需确认许可证与 ARM64 构建。
- 前端：`DataSourceEditorDialog.vue`、`datasourceIcons.ts` 与 i18n 的 `datasource.ts` 增加类型（参照 Docmost 的提交 `725e7bb21`）。
- 待确认：NAS 型号、是否允许密码登录或只允许密钥、是否有 chroot、目录规模与文件类型。
- 估算：6–8 人日（含测试）。

### 4.3 Mindmap（R5，P1）

- 后端：`internal/application/service/mindmap.go`，输入会话 ID 或消息集合，LLM 输出受 schema 约束的树 JSON（`{id,label,children,source_refs[]}`），服务端校验后存库。
- 数据：新表 `mindmaps`（`id`, `tenant_id`, `user_id`, `title`, `tree_json`, `sources`, `version`, `generated_by_ai`, 时间戳）；迁移放 `migrations/versioned`，按现有迁移范例核对是否需要覆盖多种数据库 **[待验证]**。
- 权限：只允许读取调用者本人（`Session.UserID` 匹配）的会话；`source_refs` 指向消息 ID。
- 前端：新视图，用轻量的 markmap 类库渲染（纯前端，与 ARM64 无关，需核对许可证），支持节点编辑和导出 Markdown / SVG。
- 快速路径：先让 Agent 产出 Mermaid mindmap / Markdown 大纲作为产物，验证价值后再做持久化编辑。
- 估算：MVP 5 人日，含编辑与版本约 10 人日。

### 4.4 Outlook 邮件与事项追踪（R7，P1）

**邮件接入方式未定，取决于内网 Outlook 实际开放的协议。** 先做 0.5 天探针，向邮件管理员确认：

| 问题 | 选项 |
|---|---|
| 产品 | Exchange Server（版本？）还是其他 |
| 可用协议 | IMAP4（993）/ EWS / MAPI over HTTP / ActiveSync |
| 认证方式 | 基本认证 / NTLM / Kerberos / OAuth |
| 能否创建专用邮箱 | 如 `km-agent@公司域名` |
| 能否设置转发 / 抄送规则 | |

**协议选择（按优先顺序）：**

1. **IMAP**（开放且认证为基本认证时）：与仓库现有 `ConnectorTypeIMAP` 元数据一致，Go 生态成熟，工作量最小。
2. **EWS**：Exchange 本地部署仍支持，认证多为 NTLM；Go 没有成熟的维护良好的库，需要自写 SOAP 客户端，工作量明显更大。
3. Microsoft Graph **不可用**（需要 Exchange Online 或混合部署）。

**推荐的权限设计：专用收件邮箱，而不是读取每个人的邮箱。**

- 主管 / PM 发布要求邮件时，抄送或转发到 `km-agent@…`。KM 只用一个服务账号读取这个邮箱。
- 这样不需要保存任何员工的邮箱密码，不读取个人邮件，符合"只处理被授权范围"的要求。
- 系统根据邮件的 To / Cc 地址，用 OIDC 邮箱匹配到 KM 用户，作为候选受众。
- 发件人只有在 KM 里具备主管 / PM 角色时，邮件才会生成事项草稿，其余邮件忽略或进入待处理列表（防止外部邮件注入）。
- 邮件正文不进入部门共享知识库。

**事项模块（`action_items`，WeKnora 内独立模块）：**

- 数据：`action_items`、`checklist_items`、`quiz_items`、`ack_records`、状态流转日志。
- 状态机沿用《技术实施设计说明书》§8.4：`DRAFT → PENDING_REVIEW → CONFIRMED → ASSIGNED → ACKNOWLEDGED → IN_PROGRESS → BLOCKED / DONE → VERIFIED → CLOSED`，另有 `NOT_APPLICABLE`、`NEED_CLARIFICATION`、`REJECTED`、`CANCELLED`。
- AI 只能创建 `DRAFT` / `PENDING_REVIEW`，负责人、截止日期、执行要求由主管 / PM 确认后才能发布。
- Quiz 每题保存 `source_excerpt`，只出自邮件原文；Quiz 分数不能替代真实执行验收。
- 对邮件正文与附件内容一律当作不可信输入处理（Prompt Injection）：抽取阶段只允许输出受 schema 约束的 JSON，不执行邮件中的指令，不调用任何写工具。
- 通知：先用站内提醒；仓库有 IM 适配器可复用，是否适用 **[待验证]**。
- 前提：邮件协议探针完成。估算：15–20 人日（IMAP 路径）；EWS 路径另加 5–8 人日。

### 4.5 情境 1 / 2：分析 issue、整理备忘、输出 Markdown（P0 / P1）

- 入口 1：VS Code Copilot Chat 通过 WeKnora 内置 MCP 端点调用知识库检索与问答；端点按用户创建，令牌单独签发。
- 入口 2：WeKnora 自带 Web 前端。需要原生桌面端时，仓库有 `docker/desktop`，是否满足 **[待验证]**。
- "分析 issue → 结果写到本地目录"：产物功能把结果保存为 Markdown，需确认导出格式与目录结构 **[待验证]**；缺口用"导出为 Markdown（带 front matter：主题、来源、时间）"补上，便于 Obsidian / Notion 导入。
- "多轮对话自动彙整 / `/agent 帮我整理成备忘文件`"：做成内置 Skill 或自定义 Agent 提示词模板，输入为当前会话，输出 Markdown 产物，不需要新的后端服务。

### 4.6 共享问答库与贡献者（R6，P1）

- 复用 `ChatHistoryConfig` 的隐藏知识库思路，新增共享问答库：用户对某条问答点击"分享"后，才把摘要写入部门知识库，默认匿名。
- 相似问题：提问时对共享问答库做向量检索，展示"已有人问过"；展示提问者须该用户在分享时勾选"署名"。
- 贡献者推荐：先用可解释规则（该主题署名分享的次数 + Docmost 页面最后编辑者），不做能力排名。Docmost connector 目前未保存页面作者，需要在元数据里补充 **[待验证]**。
- 隐私：未经本人同意不生成专家画像；分享与撤回写入 `audit_log`。
- 估算：8–12 人日；业务规则（谁能署名、能否联系）需业务 Owner 先确认。

### 4.7 IPC / PSS PM 场景（Yumi、Becky）

| 需求 | 做法 |
|---|---|
| BOM 成本 / 单价 / MOQ、MSI PN 反查机种 | 数据来源应是 BOM 表（Excel / ERP 导出）。WeKnora 已有数据分析工具（`internal/agent/tools/data_analysis*.go`）可对 Excel / CSV 做 SQL 式查询；先确认数据来源和更新频率 |
| 机种 SPEC 比较、流程规范查找 | 普通 RAG + 表格解析 |
| 产品计划书、SW/BIOS 需求单、规格自动带入 Word | 需要模板填充；评估沙箱执行 python-docx 的 Skill 是否满足 **[待验证]**，否则单独开发 |
| Schedule 生成、到点通知 | 复用 `automation`（`internal/application/service/automation*.go`，已有调度）**[待验证]**；ECN 状态需外部系统数据 |
| 客户 / 协力厂商机密文档 | §7.2 |

这些需求需要业务 Owner 先给样例文档与数据，再评估，当前不进入开发排期。IPC 部门如果独立部署在自己的 DGX Spark 上，则是同一套代码的另一个实例，不需要额外开发。

## 5. 分阶段计划

| 阶段 | 内容 | 退出条件 |
|---|---|---|
| P0 验证（1–2 周） | DGX Spark 上拉起完整栈；OIDC 接公司 IdP；embedding 内置模型自动生效；Docmost 现网探针；Outlook 协议探针；NAS 的 SFTP 账号与 chroot 确认；有 LLM 环境下补测聊天路径隔离；本地 vLLM 接入 | §3.5 全部通过；镜像清单与 digest 冻结；邮件协议确定 |
| P1 MVP（3–5 周） | SFTP connector；部门组织与按 Space 共享；Docmost 服务账号上线；MCP 端点与 VS Code 联调；Markdown 导出 | Randy 的 4 项需求可演示 |
| P2 知识沉淀（2–4 周） | 备忘整理 Skill；Mindmap；共享问答库与"谁问过" | haofan、Simon 第一项可演示 |
| P3 Email 事项（3–5 周） | 邮件接入（IMAP 或 EWS）；事项状态机；Checklist / Quiz；主管视图 | 邮件协议已确定、专用邮箱已创建 |
| 后续 | GitLab、PM 文档生成、Dashboard、Docmost 成员同步 | 业务 Owner 排期 |

## 6. 风险与待确认

| 风险 | 影响 | 处理 |
|---|---|---|
| 个人租户模式的配置与配额开销 | 方案 A 可能不可行 | P0 实测；备选方案 B |
| Docmost 页面级权限不同步 | 可能搜到不该看的页面 | §3.4 的 Space 粒度约束，业务确认 |
| Docmost 内部接口随版本变化（Community 无稳定 API） | connector 失效 | 固定版本；升级前跑契约测试；探针脚本纳入 CI |
| Docmost 服务账号只能密码登录、不支持 MFA | 密码轮换、泄露风险 | 专用只读账号；凭据加密存储；定期轮换 |
| Outlook 协议未知 | 邮件接入方案与工作量不确定 | P0 协议探针；优先 IMAP，其次 EWS |
| 邮件注入（恶意邮件诱导 Agent） | 越权操作 | 仅接受主管 / PM 发件人；抽取阶段无写工具；人工确认后发布 |
| NAS SFTP 账号策略（共用账号、无 chroot） | 个人目录越权 | 每人独立账号 + chroot；connector 路径校验 |
| DGX Spark 上 GPU 推理与全栈兼容 | 部署延期 | P0 验证；推理服务独立部署 |
| PM 需求（BOM、Word 生成）数据来源不清 | 排期不准 | 先收集样例 |
| 上游 WeKnora 版本漂移 | 合并成本 | 扩展隔离为独立包；固定基线 |

仍需业务 / IT 确认：公司 IdP 类型与部门 claim；Docmost Community license 对内部接口自动化读取的条款；NAS 型号、账号与 chroot 策略；Outlook 产品版本、开放协议、认证方式、能否创建专用邮箱；"署名与联系"的隐私规则；R5 / R6 / R7 的优先级。

## 7. 部署与合规

### 7.1 ARM64

对 `docker-compose.yml` 中实际启用的每个镜像检查 `linux/arm64` manifest（WeKnora 自有镜像、`paradedb`、`redis`、`minio`、sandbox、docreader；未启用的 milvus / doris / neo4j 等不必检查）。命令参考《技术实施设计说明书》附录 A。

### 7.2 机密文档与本地模型

- 使用本地模型与本地 embedding；关闭 Web 搜索与外部 MCP。
- 确认沙箱网络策略禁止出网（`internal/types/sandbox_network_policy.go`）。
- `SSRF_WHITELIST_EXTRA` 只放必要的内网地址（Docmost、NAS、Outlook、GitLab、模型服务）。
- 开启 `audit_log` 并设置保留期（`audit_log_retention.go`）。

### 7.3 GitLab 证书（开发环境，已配置）

`gitlab-pss.msi.com` 只下发叶子证书（`*.msi.com`，2027-02-03 到期）。开发模式下后端是宿主机进程：

- 合并文件 `certs/ca-bundle-dev.crt` = 系统根证书 + `certs/gitlab-pss.crt`；
- `.env.local` 设置 `SSL_CERT_FILE` 指向该文件（`scripts/dev.sh` 在 `.env` 之后加载 `.env.local`）；
- 不能只把 `gitlab-pss.crt` 设为 `SSL_CERT_FILE`，否则其他 HTTPS 出站请求会因系统根证书被替换而失败；
- 容器部署用 `Dockerfile.custom` 在构建时 `update-ca-certificates`；
- 以上文件均被 `.gitignore` 忽略。证书到期后须重新导出并重新生成合并文件。

### 7.4 版本与构建

- 不使用 `latest`（`docker-compose.yml` 默认 `WEKNORA_VERSION:-latest`），固定 release tag 与镜像 digest。
- 根目录未提交的 `Dockerfile.custom`、`docker-compose.override.yml` 是本地定制，含代理地址与国内镜像源，**不要提交**，也不要用于 DGX Spark 生产部署；生产镜像另行构建。
- 自有扩展尽量放在独立包 / 独立文件（connector、mindmap、action_items），减少与上游合并冲突。

## 8. 二次开发与上游升级策略（Connector 独立性）

### 8.1 现状评估（2026-12-03，已核对代码与提交）

先说清楚"独立"的含义：技术实施设计说明书 V1.0 的"独立 Connector"指**独立进程 / 独立服务**。本方案选择**进程内、代码级隔离**的 Go 包，理由是可以复用框架已有的调度、流式入库、游标、去重、凭据加密、删除执行与同步日志，自建独立进程要重做这些。这是对 V1.0 设计的有意调整，需评审确认。

| 维度 | Docmost | GitLab | 结论 |
|---|---|---|---|
| 实现代码自成一包 | 是，`connector/docmost/`，只依赖 `datasource`、`types`、`logger`、`utils` | 是，`connector/gitlab/`，只依赖 `datasource`、`types`、`logger` | 满足 |
| 通过公开接口接入 | 是，实现 `Connector` / `FullStreamingConnector` / `ItemFailureIsolatingConnector` | 是，实现 `Connector` / `StreamingConnector` | 满足 |
| 不改核心业务逻辑 | 基本满足，但改动了核心服务 | 满足 | 见下 |
| 来源 | **本 fork 独有**，上游没有 | **上游自带**，升级自动跟随 | Docmost 需自己维护 |
| 共享文件侵入 | 约 28 个共享文件，其中后端 5 个、前端约 23 个（含 6 语言文案） | 后端同属上游，无额外侵入 | Docmost 侵入偏多 |

Docmost 在共享文件里的改动：
- 后端：`internal/types/datasource.go`（类型常量）、`internal/types/knowledge.go`（`ChannelDocmost`）、`internal/datasource/connector.go`（元数据）、`internal/container/container.go`（注册，1 行 import + 3 行注册）、`internal/application/service/knowledge_create.go`（`usesSourceIdentityDuplicateCheck` 的 switch 里加一项）、`datasource_service.go`（曾改动一次，需复核）。
- 前端：`DataSourceEditorDialog.vue`、`datasourceIcons.ts`、`KnowledgeBase.vue`、`DocumentListView.vue`、`DocumentCardView.vue`、`doc-content.vue`、`DocumentInfo.vue`、图标资源、6 语言的 `datasource.ts` 与 `knowledge.ts`、`localeKeyAudit.test.ts`。

升级风险点（按冲突概率）：`container.go`（上游改动频繁，注册函数很长）、前端 `DataSourceEditorDialog.vue`（上游每新增数据源都会改）、`connector.go` 元数据 map、i18n 文件。核心服务里的 switch 一行改动最危险，因为合并时不易发现、冲突解决错了会静默改变去重行为。

**结论：代码层面 Docmost 已经"基本独立"，但接入层不是。** 当前做法属于"在上游文件里插行"，每次合并上游都要手工处理。需要把侵入点收敛到最少，并让合并后有自动检查。

### 8.1.1 已确认决策与执行状态（2026-12-03）

- 采用进程内隔离；**不向上游提交**，只在本地分支 `feat/km-ext` 维护；本阶段范围只含 Docmost 与 GitLab，SFTP、Outlook 等暂不开发。
- GitLab 使用上游版本，不修改。
- 已完成 Docmost 结构整理（后端）：包移至 `internal/ext/km/connector/docmost/`，类型常量与元数据移入扩展包，上游文件改动由 7 个（68 行）降到 3 个（约 11 行），详见 `docs/ext/upstream-touchpoints.md`；新增 `scripts/km-verify.sh`（构建、vet、测试、触点检查，已通过）。
- 合并演练已完成：`upstream/main`（领先 23 个提交，无 Docmost / SFTP connector）合并进 `feat/km-ext`，无冲突，`scripts/km-verify.sh` 通过。
- 前端整理已完成：Docmost 的表单、校验、设置面板移到 `frontend/src/ext/km/`，`DataSourceEditorDialog.vue` 的改动由约 100 行降到约 19 行；`vue-tsc`、相关测试 54/54、`vite build` 通过。其余前端文件仅各 1 行。
- 未完成：隔离回归测试固化为集成测试。
- 因不向上游提交，§8.2 目标 3、§8.4 的"上游贡献"条、§8.8 中"上游拒绝补丁"一项不再适用；去重能力改为 fork 内的 `km.SourceIdentityDedupe`。

### 8.2 目标

1. 新增的 KM 能力（connector、Mindmap、action_items、共享问答库）**只新增文件，不改上游文件**；不得不改的上游文件，每个文件只改 1–3 行，并有登记。
2. 合并上游后，一条命令能判断扩展是否仍然可用。
3. ~~能被上游接受的通用能力优先提交上游~~（已决定不提交上游，见 §8.1.1）。

### 8.3 目录与接入约定

```
internal/ext/km/                      # 本 fork 全部后端扩展，上游不会有此目录
  register.go                         # 唯一入口：RegisterConnectors(reg) / init() 补元数据
  connector/docmost/  connector/sftp/ connector/outlook/
  mindmap/  actionitem/  qa/
migrations/ext/                       # 扩展自己的迁移，与上游迁移编号区间分离
frontend/src/ext/km/                  # 前端扩展：视图、i18n、图标
docs/ext/                             # 本 fork 的设计文档
```

- **类型常量**放进扩展包自己（如 `ext/km.ConnectorTypeDocmost`），不再往 `internal/types/datasource.go` 和 `knowledge.go` 里加。
- **元数据**：`ConnectorMetadataRegistry` 是导出的 map，扩展包用 `init()` 往里添加条目，不修改 `internal/datasource/connector.go`。
- **注册**：`container.go` 只保留 1 行 `errs = errors.Join(errs, km.RegisterConnectors(registry))`，替代现在每个 connector 一组 import 与注册代码。
- **核心服务里的 switch**（`usesSourceIdentityDuplicateCheck`）：不再改上游函数。给上游提一个小补丁，把"按来源身份去重"变成 connector 可声明的能力（或查元数据标志），合入后 fork 不再有这处修改；合入前保留这 1 行并登记。
- **前端数据源表单**：`DataSourceEditorDialog.vue` 是硬编码各数据源字段的，扩展点不足。做法是向上游提议一个"数据源表单 schema 由后端元数据下发"的小改动；在此之前，对该文件只加最少的分支，并把 Docmost、SFTP 的字段定义抽成 `frontend/src/ext/km/` 下的独立文件，由对话框只做一行引用。
- **文案**：扩展只提供 `zh-CN`、`en-US`、`zh-TW`；`localeKeyAudit.test.ts` 要求所有语言齐全，需要确认该测试是否允许回退到 `en-US`，否则保留 6 语言的最小条目。
- **数据库迁移**：新表使用独立编号区间或独立目录，不与上游迁移编号竞争；表名统一 `km_` 前缀，避免与上游未来新表重名。
- **不改核心类型**：不给 `Session`、`KnowledgeBase`、`Knowledge` 等上游结构体加字段；需要关联时建 `km_*` 侧表，用 ID 关联。

### 8.4 Git 与升级流程

- 分支：`main` 跟踪上游，不放本地改动；`km/main` 为生产基线，`km/*` 为功能分支。
- 节奏：每个上游 release tag 做一次评估性合并（不是每个提交）。流程：`git fetch upstream` → 新建 `km/upgrade-<tag>` → 合并 tag → 跑 §8.5 检查 → 通过后再合入 `km/main`。
- 不用 rebase 改写 `km/main` 历史；用 merge，保留可回溯性。
- 开启 `git rerere`，重复冲突自动复用解决方式。
- 登记表：`docs/ext/upstream-touchpoints.md` 列出所有被改动的上游文件、行数与原因。每次评审 PR 若新增上游文件改动，必须同时更新该表。
- 上游贡献：Docmost connector 与 SFTP connector 按上游贡献规范整理后提 PR（先开 issue 确认意愿）。被接受后，从 fork 中删除并回到上游版本，维护成本归零。GitLab 的 Issue / MR / Wiki 扩展同理，优先提交上游。
- 固定版本：生产镜像基于明确的 release tag 与 commit SHA 构建，并记录 digest。

### 8.5 合并后的自动检查

建一个 CI 任务（或 `make km-verify`），合并上游后必须全部通过：

1. `go build ./...`、`go vet ./...`。
2. `go test ./internal/datasource/... ./internal/container/... ./internal/ext/...`，其中 `internal/container/datasource_registry_test.go` 已验证注册表完整。
3. 每个扩展 connector 保留编译期断言：`var _ datasource.Connector = (*Connector)(nil)` 及流式、失败隔离接口，接口签名被上游改动时立即编译失败。
4. 接入层契约测试：用 `httptest` 模拟 Docmost、SFTP 服务做端到端同步（Docmost 已有，SFTP 同样要做）。
5. 隔离回归：把 §3.1.1 的越权测试脚本固化为集成测试（个人租户、组织共享、撤销共享），每次升级必跑。
6. 前端：`npm run build` 与类型检查，`localeKeyAudit` 测试。
7. 上游触点脚本：对 `upstream-touchpoints.md` 列出的文件，检查改动是否仍在（防止合并时被静默覆盖）。

### 8.6 迁移工作量（把现状整理成上述结构）

| 任务 | 估算 |
|---|---|
| 新建 `internal/ext/km/`，迁移 docmost 包；注册与元数据改为 `init()` + 单行入口；移除对 `types` 常量的修改 | 1 人日 |
| 复核 `datasource_service.go` 的历史改动，必要时移入扩展或提上游 | 0.5 人日 |
| 向上游提去重能力声明的小补丁；合入前登记 | 1 人日（含沟通） |
| 前端：Docmost 字段定义抽到 `frontend/src/ext/km/`；对话框只留引用；确认 locale 回退 | 1.5 人日 |
| 建 `upstream-touchpoints.md`、`make km-verify`、把隔离脚本固化为集成测试 | 2 人日 |
| **合计** | **约 6 人日** |

新增的 SFTP、Outlook、Mindmap 等直接按新结构开发，不产生迁移成本。

### 8.7 对 §4 开发任务的调整

- §4.2 SFTP、§4.4 Outlook 的位置改为 `internal/ext/km/connector/…`，不再写入 `internal/datasource/connector/`。
- GitLab 保持上游版本不动；若增加 Issue / MR / Wiki，新建 `internal/ext/km/connector/gitlab_issues/`（独立类型，独立数据源），不修改上游 `gitlab` 包，避免与上游对该包的后续改动冲突。
- §4.3、§4.4、§4.6 的新表一律 `km_` 前缀，走 `migrations/ext/`。

### 8.8 风险

| 风险 | 处理 |
|---|---|
| 上游重构 `Connector` 接口或注册机制 | 编译期断言与契约测试第一时间暴露；评估性合并避免被动跟进 |
| 上游未来自己加入 Docmost / SFTP connector，与 fork 冲突 | 订阅上游 release；出现时切换到上游版本，仅保留差异补丁 |
| 上游拒绝去重能力补丁 | 保留 1 行改动并登记，合并时由 §8.5 第 7 项检查 |
| 前端数据源表单硬编码 | 最小分支 + 抽离字段定义；长期推动 schema 下发 |
| `init()` 往上游导出 map 添加条目依赖 map 保持导出 | 上游改为非导出时，改用单行注册 API，影响面仅 `register.go` |
