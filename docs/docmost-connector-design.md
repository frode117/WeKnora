# Docmost → WeKnora 数据源 Connector 实现方案

> 依据：WeKnora 官方数据源文档 <https://weknora.weixin.qq.com/docs/03-features/10-datasource.html>
> 代码基线：`WeKnora/`（Go，`internal/datasource`）、`docmost/`（v0.98.0 源码）、`docmost_mcp_test/`（现有 MCP 与 RAG 实现，已在 Docmost v0.96.0 生产环境验证）
> 版本：2026-11-28（v1.2）

**文档分工**：本文负责**选型与设计决策**（为什么这样做、为什么不那样做）。

| 想了解 | 看 |
| --- | --- |
| 怎么配置、同步会怎样表现、报错怎么办、上线验收 | 《docmost-connector-rollout.md》 |
| 代码在哪、调用链、字段映射、怎么扩展、哪些还没验证 | 《docmost-connector-implementation.md》 |

---

## 0. 结论摘要（TL;DR）

| 问题 | 结论 |
| --- | --- |
| 能否做成 WeKnora 数据源？ | **可以**。Docmost 的 REST API 具备 connector 所需的全部原语：空间列表、页面树、正文、最近变更、单页 Markdown 导出。 |
| 是否应该基于现有 Docmost MCP 实现？ | **技术上可行，但不建议作为生产主路径**。MCP 是"给 Agent 用的工具面"，不是"给同步器用的 API"：多一跳 Python 服务、内容经过 MCP 自有转换、拿不到附件、不解决删除对账、契约与 WeKnora 强耦合。 |
| 推荐做法 | **原生 Go connector（`docmost`）直连 Docmost REST**；把现有 MCP 项目的经验（增量入口、TipTap 解析、删除对账策略）**移植为代码**，而不是**引入为运行时依赖**。 |
| 折中方案 | 抽出 `pageSource` 接口（REST / MCP 两种实现），connector 的游标、去重、删除对账逻辑复用。MCP 作为 PoC 与内网过渡通道，1~2 天即可跑通。 |
| 主要技术风险 | 1) 增量只能"按 updatedAt 倒序翻页"，无 `since` 参数；2) 时间戳在协同编辑下可能滞后 → 必须内容哈希兜底；3) 页面级 ACL 与 service account 权限；4) 内网 IP 需加入 `SSRF_WHITELIST`。 |
| 工作量（1 人） | 原生路径 ≈ 10~12 人日；MCP 路径 ≈ 3~4 人日（PoC 级别）。 |

---

## 1. WeKnora 侧必须满足的契约

### 1.1 必选接口

`Connector` 基接口共 6 个方法（`Type` / `Validate` / `ListResources` / `ResolveResourceAncestors` / `FetchAll` / `FetchIncremental`），签名与行号见《docmost-connector-implementation.md》§2 架构位置表。

### 1.2 可选增强接口（决定"能不能撑住大空间"）

| 接口 | 作用 | Docmost 是否需要 |
| --- | --- | --- |
| `StreamingConnector` | 抓一条入库一条 + 断点续传（Asynq 超时 2h） | **需要**。大型空间全量必须流式，否则超时重跑白干 |
| `FullStreamingConnector` | 全量也走流式，同时保留旧游标做删除对账 | **需要**。Docmost 全量是树遍历，天然适合 |
| `ItemFailureIsolatingConnector` | 单条失败不中断整轮、游标不前进 | **需要**。页面级 ACL 会导致个别页 403 |
| `FullSyncWithCursor` | 全量同步也能对账删除 | 走流式即可覆盖 |
| `ValidateCredentials` | 仅做连通性探测（不落库） | **建议实现**，对应"测试连接"按钮 |

### 1.3 框架已兜管、connector 不需要重复做的事

- 知识入库（`applyFetchedItem`/`ingestItem`）：Markdown 字节 → 解析 → 切片 → 嵌入；更新语义是 **delete-then-recreate**。
- 凭据加密：`DataSourceConfig.ToJSON()` 对 `Credentials` 做 AES-256-GCM，connector 拿到的永远是明文，无需关心。
- 定时调度、跨实例去重、`SyncLog` 统计、自动打标签（数据源同名 tag）。
- 删除执行：connector 只需给出 `IsDeleted=true`，是否真删由 `sync_deletions` 开关决定。

> 关键推论：**connector 的产出只要"干净的 Markdown + 稳定 ExternalID + 可信的 IsDeleted"**，其余全部复用。这直接决定了下面的设计重点。

---

## 2. Docmost 侧能力盘点（逐项已验证）

### 2.1 认证

| 事实 | 证据 |
| --- | --- |
| `POST /api/auth/login`，body `{email, password}`，返回 JWT，同时下发 `authToken` cookie | `core/auth/auth.controller.ts:56`、`core/auth/services/auth.service.ts:68` |
| JWT 由 `APP_SECRET` 签名，Bearer 头或 cookie 均可 | `core/auth/strategies/jwt.strategy.ts:33` |
| **已有 `api_keys` 表 + `JwtType.API_KEY` + `@ApiKeyScope('read')`**，长生命周期 JWT | `database/migrations/20250912T101500-api-keys.ts`、`common/guards/jwt-auth.guard.ts:91` |
| 但 OSS 0.98 快照中 `generateApiToken()` **只在测试里被调用**，没有签发端点/服务 → 目前拿不到 API Key | `core/auth/services/token.service.ts:99`（唯一调用方是 `.spec.ts`） |

**设计结论**：v1 用 `email + password`，进程内缓存 token，遇 401 重登一次；`api_key` 字段预留（未来 Docmost 开放签发后可直接切换，配置项见 §3.2）。

### 2.2 资源与内容

| 能力 | 端点 | 关键约束 |
| --- | --- | --- |
| 空间列表 | `POST /api/spaces` | 扁平列表，返回 `id/name/slug`，无分页（MCP 亦如此调用） |
| 页面树 | `POST /api/pages/sidebar-pages` `{spaceId, pageId?, limit≤100, cursor}` | 按 `parentPageId` 逐层；返回 `hasChildren`；需 space 级 `Read` 权限 |
| 正文 | `POST /api/pages/info` `{pageId, format?}` | `format=json`（默认）返回 ProseMirror 对象，`format=markdown` 把 `content` 换成字符串（容器页为 `""`）；另含 `slugId`、`parentPageId`、`updatedAt` |
| 最近变更 | `POST /api/pages/recent` `{spaceId, limit≤100, cursor}` | 按 `updatedAt DESC, id DESC` 游标分页，已剔除 `deletedAt`；**无 `since` 参数** |
| 单页 Markdown | `POST /api/pages/export` `{pageId, format:"markdown", includeChildren:false, includeAttachments:false}` | 走 `prosemirror → HTML → markdown`，**由 Docmost 自己产出规范 GFM**；受 workspace/space 的 `export.disabled` 限制；**每次调用写一条 `PAGE_EXPORTED` 审计日志** |
| 回收站 | `POST /api/pages/trash` `{spaceId}` | 需 space 级 **`Edit`** 权限 → 只读账号不可用 |
| 页面 URL | — | `/s/{spaceSlug}/p/{slugId}` |
| Webhook | — | OSS 无变更回调 → **只能轮询** |
| 图片附件 | `GET /api/files/{fileId}/{fileName}`，需鉴权 | 实测：带 `Bearer` 直接返回 `image/*` 字节流（本地磁盘存储无重定向）；正文 Markdown 里是 `/api/files/<id>/<name>` 相对引用 |
| 文件附件 | 同上 | 正文里是链接（`[name](/api/files/…)`）或 `<div data-type="attachment">`，v1 不当图片处理 |

### 2.3 对 connector 设计影响最大的三个"坑"

1. **增量没有 `since`**：只能从最新往旧翻页，直到 `updatedAt < watermark`。必须设翻页上限，超限降级为全量。
2. **`updatedAt` 可能滞后**：协同编辑（Hocuspocus）落库时机不等于编辑时间。现有 MCP/RAG 项目的生产经验已明确此点（README：「預設即使 updated_at 沒有變更，也會讀取正文並以 content hash 驗證」）。因此 **watermark 只用于缩小候选集，最终以内容哈希判重**。
3. **权限不是全有全无**：`sidebar-pages` 只校验 space 级权限，页面级 ACL 在 `pages/info` 才校验 → 同一空间内会出现个别页 403。必须支持单条失败隔离，且失败条目不推进游标。

---

## 3. 方案 A（推荐）：原生 `docmost` Connector

### 3.1 目录结构

`internal/datasource/connector/docmost/` 下 8 个实现文件（`connector` / `types` / `client` / `sync` / `assets` / `cursor` / `markdown` / `errors`）+ 3 个测试文件，职责与行号见《落地说明》§2.1（文件级）与《实现说明》附录（符号级）。

### 3.2 配置模型

配置分两层，界限由框架决定：

- **Credentials**（加密存储）：`base_url` / `email` / `password` / `api_key`；
- **Settings**（明文、编辑时回显）：`parse_mode` / `folder_mode` / `include_archived` / `inline_images` / `max_inline_image_bytes`。

原因是 `data_source/credentials` 子资源只接受 `credentials` 字段（与 RSS `feed_urls` 一致）。各字段默认值、取值域与读取位置见《落地说明》§3 与《实现说明》§5.1。

### 3.3 `parse_mode`：三档正文获取路径

| 模式 | 实现 | 优点 | 代价 |
| --- | --- | --- | --- |
| `markdown`（默认） | `pages/info` + `format=markdown` | 1 页 1 请求、无需导出权限、不写导出审计日志 | 依赖 Docmost 0.97+ 的服务端序列化 |
| `export` | `pages/export` → 直接拿 `.md` | 与手工导出 100% 一致，零转换风险 | 每页一次 prosemirror→HTML→MD、受 `export.disabled` 限制、**每页一条审计日志** |
| `local` | `pages/info` + `format=json` → Go 侧转换 | 老版本兼容 | 需维护转换器；未知节点可能退化 |

原方案以 `local` 为默认、`export` 为兜底；实测 0.98 的 `PageInfoDto` 已支持 `format` 且把 `content` 换成字符串，因此默认改为 `markdown`（详见 §9 差异记录）。空正文时回退 `format=json` 本地渲染，避免服务端序列化器丢弃节点。

### 3.3.1 图片内联（正文后处理，默认开启）

Docmost 正文里的图片是私有附件引用（`/api/files/<attachmentId>/<name>`），匿名访问即死链；而 WeKnora 的图片流水线只消费**内联 data URI**。connector 在**正文渲染完成、指纹计算之前**做一次后处理：

```
markdown ──► 提取 ![alt](/api/files/<id>/<name>)
         ──► 同源校验（相对 / 协议相对 / 同 origin 绝对地址才处理）
         ──► 按附件 ID 去重，并发 4，GET 下载（Bearer + 会话 cookie，401 重登一次）
         ──► 校验 Content-Type 与大小
         ──► 改写为 data:<mime>;base64,…
         ──► 下游 docparser 落盘并改写为 local://…（STORAGE_TYPE=local）
```

关键设计：

- **只做下载与内联**，不直接写文件服务。落盘、`local://` 改写、VLM 描述全部复用 `internal/infrastructure/docparser` 的既有流水线（与 Confluence、飞书同一路径），connector 不碰租户存储。
- **同源白名单**：外链、`data:`、`provider://` 一律不碰，避免把 Bearer/cookie 发给第三方。
- **预算必须与下游对齐**：下游 `maxRemoteImages = 30`、单图 10MB，超出的内联图会被下游丢弃、裸 base64 永久留在正文里。因此 connector 侧先截断：30 张/页、50MB/页、10MB/图，跨页缓存 64MB（溢出整体清空）。
- **失败降级**：任何图片问题只记一条告警（`reason=download_failed | not_an_image | oversize | page_budget | cross_origin_redirect`）并保留原 src。**不写占位符**——占位符会让内容指纹随失败抖动，触发无意义的重复嵌入。
- **重定向护栏**：下载走 SSRF 安全客户端（仅同源重定向），并额外校验最终 URL 仍在配置的 base path 内；本地磁盘部署实测无重定向。

### 3.4 资源模型

- `Resource.Type = "space"`，`ExternalID = space.UUID`，扁平列表，`ResolveResourceAncestors` 返回空切片（与语雀一致）。
- 页面级选择（可选 P1）：`parentID = spaceID | pageID`，`ListResources` 走 `sidebar-pages` 懒加载；`ResolveResourceAncestors` 用 `pages/breadcrumbs` 回填祖先链。
- **v1 只做空间级**，理由：Docmost 空间的页面移动频繁，页面级选中的语义脆弱，且 WeKnora 侧 KB+tag 已能承担分类职责。

### 3.5 游标结构

```json
{
  "version": 1,
  "spaces": {
    "<spaceUUID>": {
      "watermark": "2026-11-28T02:00:00Z",
      "last_full_reconcile": "2026-11-27T18:00:00Z",
      "ids": ["<pageUUID>", "..."],
      "hashes": { "<pageUUID>": "9f2c1a7b3d4e5f60" }
    }
  }
}
```

- `watermark`：**只存 Docmost 返回的 `updatedAt` 最大值**，绝不用本机时钟（避免时钟偏移导致漏页）。
- `ids` + `hashes`：删除对账与"伪变更"过滤的事实来源。容量估算：单页 ≈ 36 + 16 + JSON 开销 ≈ 60B；1 万页 ≈ 600KB JSONB（PostgreSQL TOAST 可承受）。设硬上限（默认 20 万条目），超限则该轮强制全量并重建游标，同时告警。
- 游标必须实现版本号，便于后续加字段时平滑迁移（`syncStartCursor` 场景下旧游标要能被解析或安全丢弃）。

### 3.6 校验与资源列举

```go
func (c *Connector) Validate(ctx, cfg) error {
    cfg, err := parseConfig(cfg)              // ValidateConnectorBaseURL(base_url)  ← SSRF
    cli := NewClient(cfg, NewConnectorHTTPClient(30*time.Second))
    if err := cli.Login(ctx); err != nil { return err }        // 真登录，不做假探测
    _, err = cli.ListSpaces(ctx)                                // 确认能读到资源
    return err
}
```

- `ListResources(ctx, cfg, "")` → `POST /api/spaces`，过滤 `archived`（可配置），映射 `Resource{ExternalID, Name, Type:"space", URL: base/slug, ModifiedAt: 0}`。
- `ListResources(ctx, cfg, parentID!="")` → 若开启页面级选择则返回子节点，否则返回空切片。
- 实现 `ValidateCredentials`：只做 `Login + ListSpaces`，不写库。

### 3.7 同步语义（设计决策摘要）

> 逐行实现、字段映射与调用链见《docmost-connector-implementation.md》§3～§4；本节只记录“为什么这样定”。

| 环节 | 决策 | 理由 |
| --- | --- | --- |
| 全量 | 深度优先流式遍历，边遍历边 `Emit`，不缓存正文 | 大空间不能 OOM；Asynq 超时 2h，重跑代价高 |
| 检查点 | 约每 50 次变更写一次完整游标快照 | 中断最多回退 50 项；快照比增量日志简单可靠 |
| 增量 | `recent` 倒序翻页 + 早停（watermark − 10min）+ **内容指纹** | `updatedAt` 滞后是已确认现象，只靠时间戳必漏改 |
| 超预算降级 | 单空间候选 > 4000 页直接转全量 | 与其翻几十页，不如一次遍历 |
| 删除 L1 | trash 墓碑 | 便宜准确；需 space `Edit` 权限，403 后缓存能力位 |
| 删除 L2 | 周期（24h）全树只取 ID 对账 | L1 不可用时的兜底，不读正文 |
| 删除安全阀 | 清单不完整，或缺失 ≥5 且 >20% → 放弃并告警 | 权限异常时宁可少删，不可误删整库 |
| 单页失败 | 记 `SyncItemError`、游标不前进、下轮重试 | 页面级 ACL 会造成同空间个别页 403 |
| 空正文 | 跳过；曾入库过的先发删除项 | 容器页本无正文，不应记为失败 |

`FetchedItem` 各字段、`Metadata` 键名、文件名/目录规则与 URL 构造的逐项映射见《实现说明》§4.1；游标结构见 §3.5。

### 3.8 错误码、安全与可观测性

| 主题 | 权威位置 |
| --- | --- |
| 错误码清单 + 排障建议（面向使用者） | 《落地说明》§5 |
| 每个错误在代码中的分类、是否中断整轮、日志位置 | 《实现说明》§6 |
| 安全约束（SSRF、同源、凭据、图片下载） | 《落地说明》§6、《实现说明》§5.3 |

三条设计原则（其余细节以代码地图为准）：

1. 原始 status/body 只进服务端日志，对外只暴露稳定错误码（`SyncItemError.Code + Params`）；
2. 列表请求失败 ≠ 列表为空，失败绝不当作删除；
3. 图片等附属资源失败只降级、不失败页面，也不改变页面指纹。

### 3.9 注册与前端接线

改动位置清单见《落地说明》§2.2、§2.3。唯一硬约束：`ConnectorMetadataRegistry` 必须与真实实现同批提交——注册了元数据但未实现，创建数据源时会被 `ErrConnectorNotFound` 拒绝。

### 3.10 测试

用例矩阵、逐文件覆盖与执行结果见《实现说明》§7；验收命令与现网实测数据见《落地说明》§7。

### 3.11 里程碑（M0–M6 均已完成）

| 阶段 | 内容 | 人日 |
| --- | --- | --- |
| M0 | 现网连通性探针（登录、spaces、sidebar、export 权限、trash 权限、内网 SSRF） | 0.5 |
| M1 | client + types + Validate/ValidateCredentials + ListResources | 2.0 |
| M2 | `markdown.go`（移植 `docmost_mcp_test/docmost-mcp/src/content_parser.py`）+ golden 测试 | 1.5 |
| M3 | 全量流式 + checkpoint + 文件名/目录 | 2.0 |
| M4 | 增量（overlap + 哈希）+ 删除对账 + 安全阀 | 2.0 |
| M5 | 注册、元数据、前端表单、6 语言 i18n、图标 | 1.0 |
| M6 | 加固：错误码、限流退避、日志脱敏、验收演练 | 2.0 |
| 合计 | | **≈ 11** |

> 上表是原始估算。实现后又追加两项未计入：图片内联同步（v1.1）、容器页处理（v1.2）。

---

## 4. 方案 B：基于现有 Docmost MCP 的 Connector（`docmost_mcp`）

### 4.1 成本比想象中低，因为 WeKnora 已有 Go 版 MCP 客户端

- `internal/mcp/client.go:206 NewMCPClient`，底层 `transport.NewStreamableHTTP`（`:275`），已支持 Streamable HTTP / SSE / OAuth / 会话管理 / 结构化结果。
- 因此不需要自己实现 JSON-RPC 与会话握手，connector 内几十行即可建连并 `tools/call`。

### 4.2 工具映射

| Connector 方法 | MCP 工具 | 备注 |
| --- | --- | --- |
| `Validate` | `list_spaces` | 顺带验证 `DOCMOST_MCP_ACCESS_TOKEN` |
| `ListResources` | `list_spaces` | 扁平空间 |
| `FetchAll` | `list_pages`（递归）→ `read_pages`（批量） | `read_pages` 单次上限受 `MAX_BATCH_PAGES` 约束 |
| `FetchIncremental` | `list_page_changes`（`space_id`+`cursor`+`limit`）→ `read_pages` | 与 REST 的 `/pages/recent` 等价 |
| 删除对账 | **无工具** | 只能用 `list_pages` 全量取 ID，成本高于 REST（递归 N+1） |
| 附件 / ACL | 无 | 正文里是 `attachment:<id>` 伪链接 |

### 4.3 必须接受的七个代价

| # | 代价 | 影响 |
| --- | --- | --- |
| 1 | 多一个 Python 服务在信任边界内 | 部署、升级、监控、故障域翻倍；MCP 挂了同步全挂 |
| 2 | 内容经 MCP 自有转换，不是 Docmost 规范导出 | 格式与手工导出不一致；排版回归需在 Python 侧修 |
| 3 | 无附件下载能力 | 图片/附件为死链（REST 路径可后续补） |
| 4 | 无页面级 ACL | 只能服务账号视角；受限页在 `read_pages` 返回逐条错误，需二次映射 |
| 5 | 工具契约是自研的、无版本号 | WeKnora 与 Python 项目必须同步发版；任何工具改名即断 |
| 6 | 性能更低 | `list_pages` 递归 + JSON-in-text 信封 + `DOCMOST_MCP_RATE_LIMIT`/`MAX_CONCURRENT` 可能 503 |
| 7 | 错误语义要再翻译一遍 | MCP `code` → WeKnora i18n 码，双份维护 |

### 4.4 适用判断

**适合**：PoC 验证增量/删除语义（1~2 天出结果）、内网已有 MCP 且不希望改动 Docmost 侧、临时演示。
**不适合**：生产长期主路径（原因见上表 1/2/5，属结构性成本，不是调优能解决的）。

---

## 5. 可行性判定：MCP 能力 vs WeKnora 需求（逐项）

| WeKnora 要求 | 现有 MCP 是否具备 | 判定 |
| --- | --- | --- |
| 连通性校验 | `list_spaces` | ✅ 可直接满足 |
| 资源列举（扁平） | `list_spaces` | ✅ |
| 层级懒加载 + 祖先回显 | `list_pages` 递归；**无 breadcrumbs 工具**（仅 `get_page_context` 返回 breadcrumbs） | ⚠️ 需额外调用拼装，或放弃页面级选择 |
| 全量抓取 | `list_pages` + `read_pages` | ✅ 可用（性能一般） |
| 正文质量 | 自有 TipTap→Markdown-like；不支持附件实体 | ⚠️ 可用但保真度低于 `pages/export` |
| 增量（游标） | `list_page_changes`（cursor/limit） | ✅ 语义对齐 |
| 时间戳不可靠时的去重 | MCP 不做哈希，只回 `content_hash` | ✅ `get_page` 已含 `content_hash`，可直接复用 |
| 删除检测 | **无 trash 工具**，`list_page_changes` 只带 `deleted_at` 墓碑且硬删除不出现 | ❌ 需退回全量 ID 对账（成本高于 REST） |
| 单条失败隔离 | `read_pages` 返回逐条 `ok/error` | ✅ 天然支持 |
| 流式 + checkpoint | 服务端无此概念，但 connector 可在 Go 侧按批 checkpoint | ✅ |
| SSRF / 凭据加密 / 调度 | 由 WeKnora 框架承担；MCP URL 也须过 SSRF | ✅ |
| 稳定性/可运维 | 自研工具面、无版本、需额外服务 | ❌ 结构性风险 |

**结论**：MCP 路线在"读取 + 增量"上够用，在"删除对账 + 保真 + 运维"上系统性偏弱。它是一块合格的**过渡适配层**，不是终态。

---

## 6. 推荐落地路径

### 6.1 架构（推荐）

```mermaid
flowchart LR
  S[Scheduler<br/>cron 6 字段] --> SVC[DataSourceService<br/>ProcessSync]
  SVC --> C[docmost connector]
  C -->|pageSource 接口| R[Docmost REST<br/>login/spaces/sidebar/info/recent/export/files]
  C --> ST[StreamHandler<br/>逐条入库 + checkpoint]
  ST --> ING[ingestItem<br/>解析/切片/嵌入/去重]
  R -.可选实现.-> M[docmost MCP<br/>过渡/PoC]
```

**关键工程折中**：把"内容来源"抽成接口，让 REST 与 MCP 成为同一套同步逻辑的两个实现，避免二次开发：

```go
type pageSource interface {
    ListSpaces(ctx) ([]Space, error)
    WalkPages(ctx, spaceID string, fn func(PageMeta) error) error     // 全树
    RecentPages(ctx, spaceID, cursor string) ([]PageMeta, string, error)
    FetchPage(ctx, pageID string) (Markdown, hash string, err error)   // 内容 + 指纹
}
```

游标、哈希去重、删除对账、文件名与目录、错误码映射全部写在 connector 层，与来源无关。这样"先 MCP 跑通、再切 REST"不需要重写。

### 6.2 分阶段

| 阶段 | 目标 | 产出 |
| --- | --- | --- |
| P0（0.5d） | 现网探针 | 一份连通性/权限报告：`/api/spaces`、`sidebar-pages`、`pages/info`、`pages/export`、`pages/trash` 各自返回码；`SSRF_WHITELIST` 是否放通 |
| P1（3~4d） | MCP 版 PoC（可选） | `docmost_mcp` connector 跑通单空间增量，验证游标与删除语义 |
| P2（6~7d） | REST 版正式实现 | 本方案 §3 全量落地 + 单测/契约测试 |
| P3（2d） | 上线加固 | 3k 页演练、限流退避、日志脱敏、i18n、UI 文案 |
| P4（可选） | 文件附件与页面级选择 | 图片内联已完成；剩余：文件附件（PDF/docx）按独立条目入库、页面级 `parentID` 懒加载 |

### 6.3 验收标准（P2 结束）

1. 3,000 页空间全量同步 < 30 min，中途杀进程重启可从 checkpoint 续跑且不重复入库。
2. Docmost 改 10 页 → 增量恰好 10 条 updated，0 条噪声（哈希命中生效）。
3. Docmost 删 1 页 → 下一轮 `deleted=1`；删 30% → 触发安全阀、不删、状态 `partial`。
4. 受限页（页面级 ACL）→ 该条 `docmost_permission_denied`，整轮不中断，游标不前进。
5. 同步中 token 过期 → 自动重登一次，任务无感继续。
6. workspace 关闭导出 → `parse_mode=export` 明确报 `docmost_export_disabled`；`local` 正常工作。
7. 凭据接口响应永不包含密码/密文（沿用现有 DTO 剥离逻辑）。
8. 含图页面同步后，正文中不含 `/api/files/` 与裸 base64，图片以 `local://` 形式落库并出现在 `chunk_images`。
9. 容器页（无正文）不产生失败项：`failed=0`，且日志 `pages_without_body` 与页面数差额一致。

---

## 7. 风险与待确认

| 项 | 说明 | 建议 |
| --- | --- | --- |
| Docmost 版本 | 现网 v0.96.0，本地源码 v0.98.0 | 以目标环境实测为准；`api_keys` 签发能力按版本探测，不硬编码 |
| 服务账号权限 | 需 space `Read`；删除对账 L1 需 `Edit` | P0 阶段实测，若只有只读则固定走 L2 全量 ID 对账 |
| 内网地址 | Docmost 多为 `172.x` 内网 | 必须加入 `SSRF_WHITELIST_EXTRA`，否则连接失败 |
| 归档空间 | `include_archived` 默认 false | 若业务需要历史空间，开启并评估规模 |
| 附件 | 图片已内联入库；文件附件（PDF/docx）仍是链接 | 文件附件按子项入库作为后续项；UI 说明“仅同步图片” |
| 页面移动 | `ExternalID` 稳定，但目录路径变化 | WeKnora 为 delete+recreate，路径会更新；需在验收用例中覆盖 |
| 大空间游标体积 | 20 万页 ≈ 12MB JSONB | 设容量上限 + 超限全量重建；必要时改为"ID 布隆 + 分片"（P4） |

---

## 8. 一页纸对照（给决策用）

| 维度 | 原生 REST connector | 基于现有 MCP |
| --- | --- | --- |
| 新增依赖 | 无（仅 Go） | Python MCP 服务 + 网络策略 + 共享 token |
| 正文保真 | 高（可用 Docmost 官方导出兜底） | 中（MCP 自有转换） |
| 增量 | ✅ 游标 + 哈希 | ✅ 同一游标，MCP 只做搬运 |
| 删除 | ✅ trash + 全量对账双通道 | ⚠️ 仅全量对账（无 trash 工具） |
| 附件 | 可扩展 | 不可 |
| 运维复杂度 | 低 | 中高 |
| 代码量与工期 | ≈ 11 人日 | ≈ 3~4 人日（PoC） |
| 长期演进 | 跟随 Docmost 官方 API | 跟随自研 Python 工具面（双仓同步发版） |
| 建议 | **生产主路径** | **PoC / 过渡** |

---

## 9. 与原设计的差异（实测后收紧）

实现过程中有 6 处的实际做法与本文档早期设计不同，均已落到代码：

1. **正文默认走 `pages/info` + `format=markdown`**：原方案按“ProseMirror JSON 需本地转换”设计；实测 v0.98 的 `PageInfoDto` 已支持 `format`，且把 `content` 换成字符串，与 `export` 相比**不需要导出权限、不写导出审计日志**。三档变为 `markdown`（默认）/ `export` / `local`。
2. **`export` 不再作为默认**：逐页调用会产生逐页导出审计记录，量大时污染租户审计流水。
3. **资源类型复用 `wiki_space`**：前端已有该标签，避免为一个类型新增 6 语言键。
4. **未纳入 `?since=` 增量**：`/api/pages/recent` 确认无时间过滤参数，故按“倒序翻页 + 早停 + 4000 页预算 + 超预算降级全量”实现。
5. **图片从“不同步”改为“内联同步”**（v1.1）：图片最容易被引用却最容易变成死链；实测附件下载只需同源鉴权，内联后即可复用下游既有图片流水线，成本远低于新增附件子项。
6. **空正文从“失败”改为“跳过”**（v1.2）：实测容器页的 markdown 是空字符串，原实现把它当 ProseMirror JSON 解析，导致现网 57/332 页每轮报 `docmost_invalid_response`。

此外还补了一处公共改动：`internal/datasource/connector.go` 新增可选接口 `EmptyPageRecorder`，`streamSyncHandler` 实现它，把“源端无正文、主动跳过”的条目计入 `total` 与 `skipped`；未实现该接口的 handler 自动退化为 no-op，不影响其他 connector。

> 文件清单、行数、验证数据与已知限制见《落地说明》§2.1、§7、§9；逐符号位置与调用链见《实现说明》。

