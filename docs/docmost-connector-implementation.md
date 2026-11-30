# Docmost Connector 实现说明

> 读者：维护或扩展 docmost connector 的团队成员  
> 范围：拉取型 datasource connector，从触发同步到写入知识库  
> 说明：本文基于 CodeGraph 只读分析整理；推断项统一标“（推断，待验证）”，拟新增文件标“拟新增文件”，负向结论附搜索依据，其余不确定项见第 9、10 节。

**文档分工**：本文负责**实现细节**（代码位置、调用链、字段映射、扩展方式、未验证项）。

| 想了解 | 看 |
| --- | --- |
| 为什么这样设计、为什么不选 MCP、工时与追加项 | 《docmost-connector-design.md》 |
| 怎么配置、同步会怎样表现、报错怎么办、上线验收 | 《docmost-connector-rollout.md》 |

## 1. 一页摘要

docmost connector 负责把 Docmost 的 Space/Page 拉取为 Markdown 文档，写入 WeKnora 知识库，并交由后续 `document:process` 解析/索引。

- **入口**：`internal/container/container.go:2102` `initConnectorRegistry` → `:2149` 注册 `docmostConnector.NewConnector()`；同步入口为 `DataSourceService.ManualSync`（`internal/application/service/datasource_service.go:505`）或 `Scheduler.triggerSync`（`internal/datasource/scheduler.go:192`）。
- **核心调用链一句话**：触发 → `TypeDataSourceSync` → `ProcessSync` → `connectorRegistry.Get` → `processSyncStreaming` → `FetchStream/FetchFullStream` → `runSync` → `pageItem` → `streamSyncHandler.Emit` → `CreateKnowledgeFromFile`。
- **主要风险**：单页失败为软失败，允许检查点保存空指纹，但不推进 updatedAt 水位；手动同步无并发去重（依据：`ManualSync` `datasource_service.go:505-544` 未调用 `HasRunningSync`、未设置 `asynq.TaskID`）；空正文页会删除旧文档；指纹只覆盖 title+content（`sync.go:694-700` `pageFingerprint`）；同步任务重试耗尽不会把 Knowledge 标为 failed（依据：`taskTypesAffectingKnowledgeStatus` `router/task.go:372-376` 不含 `TypeDataSourceSync`）。具体待确认项见第 9、10 节。

## 2. 架构位置

| 层次 | 文件/符号 | 说明 |
|---|---|---|
| 连接器契约 | `internal/datasource/connector.go:11` `Connector` | 基接口：`Type`/`Validate`/`ListResources`/`ResolveResourceAncestors`/`FetchAll`/`FetchIncremental` |
| 可选能力 | `internal/datasource/connector.go:93` `StreamingConnector`、`:109` `FullStreamingConnector`、`:127` `ItemFailureIsolatingConnector` | 流式抓取、强制全量、单条失败隔离 |
| 空条目上报 | `internal/datasource/connector.go:151` `EmptyPageRecorder`、`:163` `RecordEmptyPage` | handler 侧可选能力；`streamSyncHandler` 实现于 `datasource_service.go:1391`，空正文条目计入 `Total`/`Skipped` |
| 注册表 | `internal/datasource/connector.go:184` `ConnectorRegistry`、`:196` `Register`、`:208` `Get` | 按 `DataSource.Type` 查找连接器 |
| 类型常量 | `internal/types/datasource.go:47` `ConnectorTypeDocmost` | 注册键 `"docmost"` |
| 注册入口 | `internal/container/container.go:2102` `initConnectorRegistry`、`:2149` `registry.Register(docmostConnector.NewConnector())` | 启动时注册 |
| docmost 实现 | `internal/datasource/connector/docmost/connector.go:14-16` | 编译期断言实现 `Connector`、`FullStreamingConnector`、`ItemFailureIsolatingConnector` |
| 状态 | `internal/datasource/connector/docmost/connector.go:20` `Connector` | 空结构体，不保存凭据或游标；依据：`connector.go:19-20` 注释与字段 |
| 消费方 | `internal/application/service/datasource_service.go:738` `connectorRegistry.Get(ds.Type)` | `ProcessSync` 按类型取连接器 |

## 3. 调用链

### 3.1 步骤

1. **触发**
   - 手动：`frontend/src/api/datasource/index.ts:147` `triggerSync` → `internal/router/routes_infra.go:347` → `internal/handler/datasource.go:447` `ManualSync` → `datasource_service.go:505` `ManualSync`。
   - 定时：`Scheduler.triggerSync`（`scheduler.go:192`）的 `HasRunningSync` 调用行 `:202`、TaskID 设置行 `:230`。
2. **入队**：`ManualSync`（`datasource_service.go:505`）的 `:531-544` 构造 `types.DataSourceSyncPayload`，`asynq.NewTask(types.TypeDataSourceSync, ...)`，队列 `QueueSync`、`MaxRetry(5)`、`Timeout(2h)`。
3. **消费**：`ProcessSync`（`datasource_service.go:658`）→ `:738` `connectorRegistry.Get(ds.Type)` → `:771` 流式分支。
4. **流式分派**：`:1490` `processSyncStreaming` → `:1471` `streamingFetch` → `docmost/connector.go:139` `FetchStream` 或 `:147` `FetchFullStream`。
5. **Connector 执行**：`docmost/sync.go:68` `runSync`：
   - `parseConfig`（`types.go:59`）、`parseResourceIDs`（`types.go:233`）、`prepareCursor`（`cursor.go:80`）、`newClient`（`client.go:74`）、`listSpaces`（`client.go:457`）。
   - 每个 root：`syncSpaceFull`（`sync.go:213`）或 `syncSpaceIncremental`（`:227`）。
   - `walkSpace`（`:262`）→ `syncPage`（`:306`）→ `renderContent`（`:545`）→ `fetchContent`（`:557`）→ `assetInliner.inline`（`assets.go:75`）→ `pageItem`（`:625`）或 `failureItem`（`:607`）。
   - **空正文/容器页分支**：`fetchContent` 返回 `errEmptyPage` 时走 `skipEmptyPage`（`sync.go:351`）而不是 `failureItem`；曾有正文的先 `emitDeleted`，随后 `datasource.RecordEmptyPage`（`:370`）上报、`emptyPages++`、以空正文指纹 `remember`，不推进水位。
6. **删除对账**：每个 space 抓取完成后调用 `reconcileIncremental`（`sync.go:403-427`）：
   - `Pages` 为空：只更新 `LastReconcile` 并 `checkpoint`；
   - 可读 trash：`listTrashPageIDs` → `applyTrash`（`:432-468`），按 trash 列表逐页 `emitDeleted`、`forget`、`mutated`，不设比例阀；
   - trash 403：标记 `TrashProbed=true`、`TrashCapable=false`，记录 info 日志；24h 内不重复 ID walk；
   - 超过 24h：`reconcileByIDWalk`（`:470-482`）→ `walkSpace(sp,false)` 只收 ID → `reconcileWith`（`:487-524`）；
   - `reconcileWith` 在 complete 为空时跳过；缺失 `>=5` 且 `>20%` 时告警并跳过（条件行 `:507`）；否则逐页 `emitDeleted`（`:526-539`）。
7. **逐条写入与 Emit 失败**：`h.Emit` 绑定 `streamSyncHandler.Emit`（`datasource_service.go:1399-1433`）→ `applyFetchedItem`（`:1090`）→ `ingestItem`（`:1831`）→ `bytesToFileHeader`（`:2086`）→ `CreateKnowledgeFromFile`（`knowledge_create.go:27`）。
   - `RetryOnFailure` 且 `Failed` 增加 → 设 `ingestErr`。**已搜索确认，docmost 包内无设置点**：`rg -n "RetryOnFailure" internal/datasource/connector/docmost` 无命中；`pageItem`（`sync.go:625-649`）与 `failureItem`（`:607-623`）均未设置，因此该分支对 docmost 不触发。
   - 非阻塞错误或 `ErrInvalidFileType` → 计数后返回 nil；
   - `isolateItemFailures=true` 且非全局错误 → 连续失败计数；`<10` 返回 `ErrItemIngestFailed`，`syncPage` 捕获后 `markFailed`（`sync.go:323-329/340-345`）；
   - 达到 10 次或全局错误 → 设 `ingestErr`，不发布最终游标；`Checkpoint`（`:1438`）在 `ingestErr != nil` 时直接返回错误（`:1439-1441`）。
8. **检查点节奏**：`checkpointEvery=50`（`sync.go:20`）；`syncRun.unsaved` 初始为 1（`:87`），`mutated`（`:161-167`）递增后判断 `>=50`，因此是**约每 50 次 mutated 计数**触发一次 `checkpoint`（首次在第 49 次 mutated 触发，因为初始 `unsaved=1`）；`checkpoint`（`:150-159`）→ `streamSyncHandler.Checkpoint`（`datasource_service.go:1438`）→ `UpdateSyncState`（`datasource_repo.go:124`）；`abort`（`sync.go:171-181`）在未取消时先保存已产生进度。
9. **失败重试与 dead-letter**：`processSyncStreaming`（`:1490`）的 `:1553-1569` 在 `fetchErr`/`ingestErr` 时写 `failed` 并返回；`ManualSync`（`:505`）的 `:543-544` 设置 `MaxRetry(5)`、`Timeout(2h)`；重试耗尽由 `asynqdl.MiddlewareWithCallback` 记录 `task_dead_letters`（`router/task.go:247-248`）。由于 `TypeDataSourceSync` 不在 `taskTypesAffectingKnowledgeStatus`（`:372-376`），`newDeadLetterKnowledgeFailer`（`:387`）在 `:403-405` 返回，不更新 Knowledge 状态。

### 3.2 时序图

```mermaid
sequenceDiagram
    autonumber
    actor U as 用户/定时器
    participant H as DataSourceHandler
    participant Q as Asynq sync 队列
    participant S as DataSourceService
    participant R as ConnectorRegistry
    participant C as docmost.Connector
    participant SR as syncRun
    participant API as Docmost REST API
    participant SH as streamSyncHandler
    participant KS as KnowledgeService

    alt 手动同步
        U->>H: POST /datasource/:id/sync
        H->>S: ManualSync
        S->>Q: TypeDataSourceSync
    else 定时同步
        U->>S: Scheduler.triggerSync
        S->>Q: TypeDataSourceSync + TaskID
    end

    Q->>S: ProcessSync
    S->>R: Get(ds.Type)
    R-->>S: docmost.Connector
    S->>S: processSyncStreaming
    S->>C: FetchStream / FetchFullStream
    C->>SR: runSync

    SR->>API: listSpaces
    loop 每个 space
        SR->>API: listChildPages
        loop 每个 page
            SR->>API: pageInfo / export
            API-->>SR: Markdown
            SR->>SR: assetInliner.inline
            SR->>SR: pageFingerprint
            SR->>SH: Emit(pageItem)
            SH->>KS: CreateKnowledgeFromFile
            alt Emit 返回 ErrItemIngestFailed
                SH-->>SR: ErrItemIngestFailed
                SR->>SR: markFailed(空指纹，不推进水位)
            else Emit 返回全局错误
                SH-->>SR: ingestErr
                SR-->>S: abort / 不发布最终游标
            end
            alt 约每 50 次变更
                SR->>SH: Checkpoint(cursor)
                SH->>S: UpdateSyncState
            end
        end

        SR->>SR: reconcileIncremental
        alt trash 可读
            SR->>API: listTrashPageIDs
            API-->>SR: trashed IDs
            SR->>SR: applyTrash → emitDeleted
        else trash 403 或不可读
            SR->>SR: 24h 后 reconcileByIDWalk
            SR->>SR: reconcileWith 安全阀(20%/5)
            SR->>SR: emitDeleted
        end
    end

    alt fetchErr / ingestErr
        S->>S: updateSyncRunResult(failed)
        S-->>Q: 返回 err，Asynq 重试
        Q->>Q: 重试耗尽 → task_dead_letters
    else 完成
        S->>S: updateSyncRunResult(success/partial)
    end
```

## 4. 数据流与字段映射

### 4.1 映射表

| DocMost 字段/来源 | 中间结构 | WeKnora 字段 | 转换函数/位置 |
|---|---|---|---|
| `space.id` | `space.ID` `types.go:255` | `FetchedItem.SourceResourceID`；`Knowledge.Metadata["docmost_space_id"]`/`["source_resource_id"]` | `client.listSpaces` `client.go:457`；`pageItem`（`sync.go:625`）的 `:634/638`；`ingestItem`（`datasource_service.go:1831`）的 `:1859-1863` |
| `space.name`/`slug`/`id` | `space.displayName()` `types.go:263` | `Metadata["docmost_space_name"]`；`FileName`/`FolderPath` 前缀；`Metadata["docmost_page_path"]` 前缀 | `pageItem`（`sync.go:625`）的 `:639`；`fileName`（`:662`）的 `:662-672`；`ancestorTitles`（`:677`）的 `:677-691` |
| `space.slug` | `space.Slug` `types.go:257` | `FetchedItem.URL` → `Knowledge.Metadata["source_url"]` | `pageURL`（`sync.go:651`）的 `:651-660`；`ingestItem`（`:1831`）的 `:1885-1887` |
| `page.id` | `page.ID` `types.go:275` | `FetchedItem.ExternalID` → `Metadata["external_id"]` | `pageItem`（`sync.go:625`）的 `:627`；`ingestItem`（`:1831`）的 `:1860` |
| `page.slugId` | `page.SlugID` | `FetchedItem.URL`；`Metadata["docmost_slug_id"]` | `pageURL`（`sync.go:651`）的 `:659`；`pageItem`（`:625`）的 `:641` |
| `page.parentPageId` | `page.ParentPageID` | `Metadata["docmost_parent_id"]`；`pageRecord.Parent`；目录路径 | `pageItem`（`sync.go:625`）的 `:642`；`cursor.remember` `cursor.go:126`；`ancestorTitles`（`:677`）的 `:677-691` |
| `page.title` | `page.title()` `types.go:296` | `FetchedItem.Title`；**`Knowledge.Title` 实际取 `FileName`** | `pageItem`（`sync.go:625`）的 `:628`；`ingestItem`（`:1831`）的 `:1936`；`createKnowledgeFromFile`（`knowledge_create.go:36`）的 `Knowledge` 字面量 `:179-197`，字段 `:184-185` |
| `page.content`（Markdown/ProseMirror） | `page.markdownString()` `types.go:314`；`renderPageMarkdown`（`internal/datasource/connector/docmost/markdown.go:26`） | `FetchedItem.Content` → 上传文件 → `Knowledge.FilePath/FileSize/FileHash` | `fetchContent`（`sync.go:557`）的 `:557-597`；`renderContent`（`:545`）；`pageItem`（`:625`）的 `:629`；`ingestItem`（`:1831`）的 `:1932-1936`；`createKnowledgeFromFile`（`knowledge_create.go:36`）的 `:98`、`:186-214` |
| 无（docmost 不设置） | `FetchedItem.CreatedAt` 保持零值 | `Knowledge.Metadata["source_created_at"]` 由 connector metadata 写入 | `pageItem`（`sync.go:625`）的 `:633` 只设 `UpdatedAt`、`:645` 写 metadata；`types/datasource.go:339-340`；`ingestItem`（`:1831`）的 `:1864-1875` |
| `page.Space.Slug`（嵌套） | `page.Space` `types.go:286` | `FetchedItem.URL` 的 slug 段 | `sync.go:651-660` `pageURL`：`p.Space != nil && p.Space.Slug != ""` 时覆盖 `sp.Slug`；slug 或 `p.SlugID` 为空则 URL 为空（API 是否实际返回 `space.slug` 待验证，见 10.1） |
| `settings.folder_mode` | `config.folderMode` | `FetchedItem.FileName` → `Knowledge.FileName` / `Knowledge.FolderPath` | `fileName`（`sync.go:662`）的 `:662-672`：`space` 加 space 名，`tree` 加祖先标题，默认仅文件名；`createKnowledgeFromFile`（`knowledge_create.go:36`）的 `:49-56` 拆分 `customFileName`，`:184-187` 写入 `FolderPath`/`FileName` |
| `settings.parse_mode=export` | `config.parseMode` | `FetchedItem.Content`（Markdown） | `sync.go:557-568` `fetchContent` → `client.go:577-601` `exportPage`；空 body → `errEmptyPage`；JSON 信封尝试 `itemEnvelope[string]` 解包 |
| `settings.parse_mode=local` | `config.parseMode` | `FetchedItem.Content`（本地渲染 Markdown） | `sync.go:569-574` `fetchContent` → `client.go:561-574` `pageInfo(...,"json")` → `markdown.go:26` `renderPageMarkdown` |
| `settings.parse_mode=markdown`（默认） | `page.Content` | `FetchedItem.Content` | `sync.go:575-597`：先 `pageInfo(...,"markdown")`；`markdownString` 失败或空时回退 `format=json` 本地渲染；空正文 `errEmptyPage` |
| `page.updatedAt` | `page.updated()` `types.go:303` | `FetchedItem.UpdatedAt`；`Metadata["source_updated_at"]`；cursor `Watermark` | `pageItem`（`sync.go:625`）的 `:633/646`；`formatSourceTime` `:702-707`；`spaceCursor.advance` `cursor.go:149-157` |
| `page.createdAt` | `page.created()` `types.go:305` | `Metadata["source_created_at"]` | `pageItem`（`sync.go:625`）的 `:645`；`ingestItem`（`:1831`）的 `:1870-1872` |
| `page.lastUpdatedById` | `page.LastUpdatedByID` | `Metadata["docmost_last_updated_by"]` | `pageItem`（`sync.go:625`）的 `:644` |
| 固定渠道 | `types.ChannelDocmost` | `Metadata["channel"]="docmost"`；`Knowledge.Channel` | `pageItem`（`sync.go:625`）的 `:636-637`；`ingestItem`（`:1831`）的 `:1852-1856`；`createKnowledgeFromFile`（`knowledge_create.go:36`）的 `:184` |
| 删除信号 | `emitDeleted` `sync.go:526-539` | `FetchedItem.IsDeleted=true` → 删除 Knowledge | `applyFetchedItem` `datasource_service.go:1094-1143` |

### 4.2 分页

- 统一信封：`listEnvelope[T]`（`types.go:353-362`），字段 `data.items`、`data.meta.limit/hasNextPage/nextCursor`。
- 调用点：`listSpaces` `client.go:457`、`listChildPages` `:487`、`recentPages` `:528`、`listTrashPageIDs` `:606`。
- 常量：`pageLimit=100`、`maxPaginationRounds=10000`（`client.go:30-31`）。
- `recentPages` 无服务端 `since` 参数，由调用方 `stop` 回调按 `updatedAt` 截断（`client.go:528-559`）。

### 4.3 增量与对账

- `syncSpaceIncremental`（`sync.go:227-258`）：无水位或 `Overflow` → 全量；`since = watermark - 10min`（`watermarkOverlap` `:34-37`）；窗口超过 `maxRecentPagesPerSpace=4000`（`:28`）→ 全量；否则逐页 `syncPage` 后进入 `reconcileIncremental`。
- `reconcileIncremental`（`:403-427`）：`Pages` 为空 → 更新 `LastReconcile` + `checkpoint`；`TrashCapable || !TrashProbed` → `listTrashPageIDs`；成功 → `applyTrash`；`errTrashForbidden` → 标记不可读 + info 日志，之后按 `reconcileInterval` 走 ID walk；其他错误 → `abort`。
- `applyTrash`（`:432-468`）：以 trash 列表为准，不设比例阀（依据：`sync.go:429-431` 注释明确 trash 列表权威、无 drop-ratio guard）；只对 known 中出现在 trash 的页 `emitDeleted`、`forget`、`mutated`；结束更新 `LastReconcile` 并 `checkpoint`。
- `reconcileByIDWalk`（`:470-482`）：`walkSpace(sp,false)` 只收完整 ID 集合 → `reconcileWith` → `LastReconcile`、`Overflow=false`、`checkpoint`。
- `reconcileWith`（`:487-524`，安全阀条件 `:507`）：`complete` 为空 → 告警并跳过；缺失 `>=5` 且 `>20%`（条件行 `:507`）→ 告警并跳过；否则排序后逐页 `emitDeleted`、`forget`、`mutated`，最后 `checkpoint`。

### 4.4 去重与幂等

| 层级 | 位置 | 机制 |
|---|---|---|
| 单轮 | `syncRun.seen` `sync.go:58/310-313` | 同一页只处理一次 |
| 跨轮 | `pageFingerprint` `:694-700`（title+content）、`pageRecord.Hash` `cursor.go:26`、`record` `:126` | 指纹相同则 `RecordUnchangedItem` |
| 游标 | `prepareCursor` `cursor.go:80-91`、`Checkpoint` `datasource_service.go:1438` | 完整快照；失败重试从 `LastSyncCursor` 恢复（依据：`processSyncStreaming`（`:1490`）的 `:1563-1564` 注释） |
| 知识库 | `usesSourceIdentityDuplicateCheck` `knowledge_create.go:1205-1213`、`checkKnowledgeForCreation` `knowledge_datasource_replace.go:28-35` | `datasource_id + external_id` 作用域去重 |
| 更新 | `FindByDataSourceExternalID` `datasource_service.go:1894`、`ReplaceKnowledgeFromDataSource` `knowledge_datasource_replace.go:73-130` | 通过 `ReplaceKnowledgeFromDataSource` 替换旧行（事务边界待验证） |
| 任务 | `scheduler.go:230` `dssync:<id>:<minute>` | 定时任务幂等；手动同步未使用 TaskID（依据：`ManualSync`（`:505`）的 `:543-544` 只设置 Queue/MaxRetry/Timeout，无 `asynq.TaskID`） |

## 5. 配置与认证

### 5.1 Connector 配置

| 名称 | 默认值 | 读取位置 | 用途 | 必填 |
|---|---|---|---|---|
| `credentials.base_url` | 无；可回退 `settings.base_url` | `docmost/types.go:63-68` `parseConfig` | Docmost 根 URL；`normalizeBaseURL` `:199-221` 校验 + SSRF | 是（二选一） |
| `settings.base_url` | 无 | `types.go:65-67` | base_url 备选位置 | 否 |
| `credentials.email` | 空 | `types.go:73-83` | 邮箱登录 | 条件必填 |
| `credentials.password` | 空 | `types.go:74/80-82` | 密码登录 | 条件必填 |
| `credentials.api_key` | 空 | `types.go:75-76` | Bearer API Key，优先于邮箱密码 | 条件必填 |
| `resource_ids` | 无；至少 1 个 | `types.go:233-252` `parseResourceIDs`；`sync.go:76/103` | 选择同步的 Space | 是 |
| `settings.parse_mode` | `markdown` | `types.go:89-92`；常量 `:29-33` | `markdown`/`export`/`local` | 否 |
| `settings.folder_mode` | `none` | `types.go:93-96`；常量 `:36-40` | 文件名目录层级 | 否 |
| `settings.include_archived` | `false` | `types.go:97-100` | 是否包含归档 Space | 否 |
| `settings.inline_images` | `true` | `types.go:101-104` | 内联私有附件图片 | 否 |
| `settings.max_inline_image_bytes` | `10MiB`（`client.go:38` `maxImageBytes`；范围 64KiB–10MiB） | `types.go:105-109`；`assets.go:64-68` | 单附件内联上限 | 否 |

### 5.2 环境变量与数据源级字段

| 名称 | 默认值 | 读取位置 | 用途 | 必填 |
|---|---|---|---|---|
| `SSRF_WHITELIST` | 项目基线（具体值**待验证**） | `internal/utils/security.go:1006` `loadSSRFWhitelist` | 出站白名单；影响 base_url 校验 | 否 |
| `SSRF_WHITELIST_EXTRA` | 空 | `security.go:1011`、`:1139-1152` | 追加白名单 | 否 |
| `SSRF_DNS_WHITELIST_ONLY` | `false`（空值） | `security.go:1228` `SSRFWhitelistOnlyEnabled` | 白名单外域名 DNS 前拒绝 | 否 |
| `SYSTEM_AES_KEY` | 未设置（`GetAESKey` 在空值时返回 nil，`crypto.go:19-20`） | `internal/utils/crypto.go:19-20` `GetAESKey`；`types/datasource.go:553` `ToJSON` | 凭据 AES-256-GCM 加密/解密；未设置时 `ToJSON` 原文写入 | 否（生产建议设置） |
| `sync_schedule` | 空（`FindActive` 以 `sync_schedule != ''` 过滤，`datasource_repo.go:166-177`） | `ValidateSyncSchedule`（`scheduler.go:25`）、`Scheduler.Start`（`:73`）、`addEntryLocked`（`:169`） | 定时触发 cron | 否 |
| `sync_mode` | `incremental`（GORM 标签） | `types/datasource.go:96`；`datasource_service.go:1509` | `full` 强制全量 | 否（已有数据行/迁移**待验证**） |
| `sync_deletions` | `true`（GORM 标签） | `types/datasource.go:105`；`datasource_service.go:1096` | 是否处理删除 | 否（已有数据行/迁移**待验证**） |
| `conflict_strategy` | `overwrite`（GORM 标签） | `types/datasource.go:102`；`datasource_service.go:1903` | 已存在时覆盖/跳过 | 否（已有数据行/迁移**待验证**） |

### 5.3 认证与敏感信息

- API Key：`newClient` `client.go:74-82` 直接作为 `token`；`authToken` `:102-114` 返回；请求头 `Authorization: Bearer`（`call`（`:195`）的 `:215`、`downloadImage`（`:351`）的 `:363`）。
- 邮箱/密码：`login` `client.go:119-181` 请求 `/api/auth/login`，接受 `authToken` Cookie 或 JSON `accessToken`/`token`；MFA 返回 `ErrInvalidCredentials`（`:154-161`）。
- 401：`call`（`:195`）的 `:233-239` / `downloadImage`（`:351`）的 `:384-390` 在非 API Key 模式重登一次并重放；最终 401 经 `httpError.Unwrap` `:50-55` 变为 `ErrInvalidCredentials`。
- 图片请求在非 API Key 模式同时发送 Bearer 与 `authToken` Cookie（`downloadImage`（`:351`）的 `:364-370`）；API Key 绝不作为 Cookie。
- 跨源保护：`newClient`（`:74`）的 `:80` 设置同源重定向；`withinBaseScope` `:336-345` 限定 base path。
- 敏感信息：`parseConfig` 拒绝 base_url 内嵌凭据（`types.go:199-221`）；凭据落库加密由 `internal/types/datasource.go:553` `DataSourceConfig.ToJSON` 处理，密钥读取 `internal/utils/crypto.go:19-20` `GetAESKey`（环境变量 `SYSTEM_AES_KEY`，未设置时不加密）；`httpError` 只暴露 op/status（`client.go:41-48`）。

## 6. 错误处理与边界

| 场景 | 处理方式 | 是否整批失败 | 日志/可观测性位置 |
|---|---|---|---|
| 网络/DNS/TLS 错误 | `call` 重试最多 3 次；`networkError` 统一包装 `ErrFetchFailed`；`Retry-After>60s` 直接 `httpError` | 列表/抓取路径通常整批失败（`abort`）；单页可转 `failureItem` | `SyncResult.Errors`；`SyncLog.ErrorMessage`；`logger.Warnf/Errorf`（`sync.go`/`datasource_service.go`） |
| 429/5xx | 退避重试；超过 60s 不重试 | 可能整批失败 | 同上 |
| 401/认证失败 | `httpError.Unwrap` → `ErrInvalidCredentials`；`fatal` `sync.go:140-148` 中止 | 是 | `SyncLog` failed；Asynq 重试；dead-letter |
| 登录 400/403/MFA | `login` `client.go:146-152` 统一标 `ErrInvalidCredentials` | 是 | `SyncLog`；服务端日志 |
| Space/Page 列表失败 | `mapListingError` `errors.go:90-99` + `abort` | 是 | `SyncLog`；日志 |
| 单页正文获取失败（非认证/取消） | `failureItem` + `markFailed`，不推进水位、下轮重试 | 否 | `SyncResult.Errors`（`error_reason_code`） |
| 空正文页 | `skipEmptyPage`；曾有正文则先发 `emitDeleted` | 否 | `RecordEmptyPage`；日志 |
| 图片下载失败 | `assetInliner` 保留原 `src`，不计 `Failed` | 否 | 服务端 warning（具体符号**待补**） |
| 单页入库失败 | `applyFetchedItem` 计数；`Emit` 隔离连续失败，上限 `maxConsecutiveIsolatedIngestFailures=10`（`datasource_service.go:1351`） | 通常否；连续 10 次/全局错误时是 | `SyncResult.Errors`；`SyncLog.ItemsFailed` |
| Emit 连续失败/全局错误 | 连续 10 次或 `isGlobalIngestAbortError` → 设 `ingestErr`，阻止 Checkpoint 和最终游标 | 是（当前流） | `SyncLog` failed；`SyncResult.Errors` |
| 删除失败 | 软返回，计 `DeletionFailed`；通常只等下次全量同步 | 否 | `SyncLog` partial 文案；`result.DeletionFailed` |
| 对账安全阀触发 | 跳过删除并告警，不计失败 | 否 | 日志 warning；`result.Deleted` 不变 |
| Checkpoint 进度写失败 | `Checkpoint`（`:1438`）的 `UpdateResult` `:1461-1463` 仅告警；游标已写 | 否 | `logger.Warnf` `datasource_service.go:1461-1463` |
| 同步任务重试耗尽 | dead-letter；不更新 Knowledge 状态（`TypeDataSourceSync` 不在状态集，`task.go:372-376`） | 是（任务失败） | `task_dead_letters`；`newDeadLetterKnowledgeFailer` `task.go:387-452` |
| 并发手动同步 | 无 `HasRunningSync`、无 TaskID（依据：`ManualSync` `:505-544` 未调用 `HasRunningSync`、未设置 `asynq.TaskID`）；可能重叠 | 不适用 | 两条 `sync_logs` running；游标可能 last-writer-wins（推断，待验证） |

## 7. 测试与本地验证

### 7.1 已有测试

| 文件 | 代表测试 | 覆盖 |
|---|---|---|
| `internal/datasource/connector/docmost/docmost_test.go` | `TestParseConfig` `:37`、`TestParseResourceIDs` `:94`、`TestRenderPageMarkdown` `:110`、`TestCursorRoundTrip` `:152`、`TestFullSyncEmitsPagesAndDeletesTrashedPages` `:341`、`TestValidateRejectsBadCredentials` `:404` | 配置、游标、全量/增量、删除 |
| `internal/datasource/connector/docmost/assets_test.go` | `TestInlineImagesRewritesAttachments` `:99`、`TestInlineImagesRetriesExpiredSession` `:182`、`TestImageMime` `:214` 等 7 个 | 图片内联、401 重登、MIME |
| `internal/datasource/connector/docmost/body_test.go` | `TestMarkdownStringClaimsEmptyBody` `:13`、`TestBodylessPageDeletesItsStaleDocument` `:87` 等 6 个 | 正文形态、空页删除 |

Mock：`allowTestServer` `docmost_test.go:19`、`testConfig` `:27`、`fakeDocmost` `:221`、`fakeAttachmentServer` `assets_test.go:18`、`collector` `connector.go:104`、`emptyPageCounter` `body_test.go:78`。

### 7.2 运行

```powershell
go test ./internal/datasource/connector/docmost/... -count=1 -v
```

单个用例：

```powershell
go test ./internal/datasource/connector/docmost -run TestFullSyncEmitsPagesAndDeletesTrashedPages -count=1 -v
```

项目 Go 版本 `go 1.26.0`（`go.mod:3`）；全量 `make test` 会先跑 `scripts/docker-entrypoint_test.sh`（`Makefile:113-115`）。

### 7.3 建议补测

| 测试点 | 对应符号 |
|---|---|
| 网络/429/401 重试与分类 | `call` `client.go:195-262`、`networkError` `:183-191`、`retryAfter` `:284-295` |
| 单页失败 → 下轮重试 | `syncPage` `sync.go:306-349`、`markFailed` `:378-387` |
| 分页/增量窗口超限 | `listSpaces` `client.go:457`、`listChildPages` `:487`、`recentPages` `:528`、`syncSpaceIncremental` `:227-258` |
| 删除安全阀/trash 403 | `reconcileWith` `:487-524`、`reconcileIncremental` `:403-427` |
| Checkpoint/中止语义 | `checkpoint` `:150-181`、`streamSyncHandler.Emit` `datasource_service.go:1399-1433` |
| 非默认 parse_mode/API Key/子路径 | `fetchContent` `:557-597`、`authToken` `client.go:102-114`、`pageURL` `:651-660` |
| service 层 docmost 写入/游标 | `ProcessSync` `datasource_service.go:658`、`Emit` `:1399`、`Checkpoint` `:1438`；参考 `datasource_stream_test.go`、`datasource_item_isolation_test.go` |
| 401 fatal | `httpError.Unwrap` `client.go:50-55`、`fatal` `sync.go:140-148` |

## 8. 扩展指南

### 8.1 新增资源类型

| 改动点 | 文件/符号 |
|---|---|
| 复合 ID 编解码 | 拟新增文件 `docmost/resource.go`；参考 confluence `resource.go:23` `makePageResourceID`、`:27` `parseResourceID` |
| 选择校验 | `docmost/types.go:233` `parseResourceIDs`；`connector.go:34` `Validate` |
| 资源列表 | `connector.go:60` `ListResources`（顶层 Space、`parentID` 子项用 `client.go:487` `listChildPages`） |
| 祖先还原 | `connector.go:98` `ResolveResourceAncestors` |
| 同步根分派 | `docmost/sync.go:68` `runSync`、`:192` `dropSpace`（防止单页选择被当整空间删除） |
| 测试 | `docmost_test.go:94` `TestParseResourceIDs`、`:221` `fakeDocmost` |

`docmost/resource.go` 为**拟新增文件，仓库中不存在**（依据：`internal/datasource/connector/docmost/` 当前目录列表无该文件）；附录不将其与已有符号混排。

推荐顺序：ID 编解码 → `parseResourceIDs` → `ListResources` → `ResolveResourceAncestors` → `runSync`/`dropSpace` → 测试。

### 8.2 新增字段映射

| 改动点 | 文件/符号 |
|---|---|
| API 字段 | `docmost/types.go:274` `page` |
| 主映射 | `docmost/sync.go:625` `pageItem` |
| 失败/删除映射 | `:607` `failureItem`、`:526` `emitDeleted` |
| 变更检测 | `pageFingerprint`（`sync.go:694`）、`syncPage`（`:306`）的调用行 `:332`；`cursor.go:26` `pageRecord` |
| 路径/URL | `:651` `pageURL`、`:662` `fileName` |
| 服务消费 | `types/datasource.go:312` `FetchedItem`；`datasource_service.go:1831` `ingestItem`、`:1090` `applyFetchedItem`、`:1070` `fetchFailureSyncError` |
| 测试 | `docmost_test.go:341` 字段断言、`:206` `TestPageFingerprint` |

推荐顺序：类型 → `pageItem` → fingerprint/游标 → 服务消费检查 → 测试。若新字段不进入 fingerprint，增量同步不会刷新旧 metadata（推断，待验证）。

建议补测：修改仅 metadata 的字段后跑增量同步，断言 `RecordUnchangedItem`（`sync.go:336`），验证上述推断。

### 8.3 新增同步触发方式

| 改动点 | 文件/符号 |
|---|---|
| Payload/Trigger | `internal/types/datasource.go:515-538` `DataSourceSyncPayload`（`Trigger` `:519`；`MaxItems` `:537` 是否被消费**待确认**） |
| 入队 helper | `datasource_service.go:505-571` `ManualSync`；建议抽取 SyncLog+payload+Enqueue |
| 审计 | `ManualSync`（`datasource_service.go:505`）的 `:560/569` 当前写死 `"manual"`，需改为读 `payload.Trigger` |
| 新入口 | `internal/handler/datasource.go:447`、`internal/router/routes_infra.go:347`；webhook 可参考 `routes_agent.go:303`（待确认复用方式） |
| 前端 | `frontend/src/api/datasource/index.ts:147` |
| 消费侧 | `ProcessSync`（`datasource_service.go:658`）的 `:754` 配置解析后用副本覆盖 `ResourceIDs`；`:771` 流式、`:780` 批量 |
| 幂等 | `scheduler.go:230` 的确定性 TaskID 模式 |

推荐顺序：Trigger 常量/payload → 公共入队 helper → handler/route/前端 → 消费侧资源范围覆盖 → 幂等 TaskID → 测试。docmost connector 通常无需改；`FetchStream` 从 `config.ResourceIDs` 取范围，克隆 config 即可。

## 9. 残余风险摘要

- 原第 9 节 10 项去向见 10.3；第 9 节不保留重复行。
- 第 10 节表 A 另含两项，见 10.1；依据：原第 9 节项逐行比对，第 9 节不重复列名。
- 详细验证计划见第 10 节。

## 10. 待确认与已解决事项

### 10.1 表 A：待确认事项

| 事项 | 当前已知 | 风险 | 验证方法 | 建议确认人 |
|---|---|---|---|---|
| `SSRF_WHITELIST` 项目基线值 | `loadSSRFWhitelist`（`security.go:1006`）的 `:1011`、`:1050` 相关行读取环境变量；前序搜索 `rg -n "SSRF_WHITELIST" internal` 命中 `internal/utils/security.go` 及多处测试，未发现基线常量；部署基线待复核 | 部署环境缺少基线时，Docmost base_url 可能被 SSRF 校验拒绝 | 检查 compose/.env/部署清单中的 `SSRF_WHITELIST`/`SSRF_WHITELIST_EXTRA` | platform-security owner（待定） |
| 已有数据源的默认值 | GORM 标签：`sync_mode=incremental`（`types/datasource.go:96`）、`sync_deletions=true`（`:105`）、`conflict_strategy=overwrite`（`:102`） | 已有行或迁移可能早于标签，实际行为与文档不符 | 查迁移脚本；抽样 `SELECT sync_mode,sync_deletions,conflict_strategy FROM data_sources` | service owner（待定） |
| `page.Space.Slug` 的 API 填充 | `pageURL` 分支 `sync.go:651-660`；`page.Space` `types.go:286` | 若 `/api/pages/info` 不返回 `space.slug`，页面 URL 可能使用空的 `space.Slug` 或为空 | mock `pageInfo` 返回 `space.slug`；或真实 Docmost 抓包 | connector owner（待定） |
| 前端按 `Resource.Type` 分支 | `DataSourceEditorDialog.vue` 存在资源树逻辑，未逐行读 | 新增资源类型可能无法正确显示/展开 | 阅读组件与现有前端测试，补 type 渲染用例 | frontend owner（待定） |
| Trigger 审计硬编码与 `MaxItems` | `datasource_service.go:560/569` 写死 `"manual"`；`types/datasource.go:537` 定义 `MaxItems` | 新触发方式的审计记录错误；`MaxItems` 可能被误认为生效 | 搜索 `trigger` 赋值与 `MaxItems` 读取点；补触发方式测试 | trigger owner（待定） |
| datasource webhook 是否存在 | 前序搜索 `rg -n 'Trigger: "(webhook\|api)"' --glob '*.go' .` 返回 0 命中；`internal/router` 中 `webhook` 仅命中 `routes_agent.go:265` 的 embed relay，未发现 datasource webhook 路由（待复核） | 若已有隐性 webhook，新增入口会重复；若无，需新建鉴权/验签 | 全仓搜索路由注册与 `DataSourceSyncPayload` 构造点 | trigger owner（待定） |
| `MetaKeySelectedResourceDeleted` 使用范围 | 常量 `types/datasource.go:455`；feishu `core/engine.go:175-183` | docmost 的删除语义与“直选资源删除”不同，误用会导致跳过删除或错误展示 | 全仓搜索常量引用；梳理各 connector 删除事件 | connector/service owner（待定） |
| 其他 connector 的 `Resource.Type` 全集 | 已见 `wiki_space`/`folder`/`document`/`file` | 新类型命名与前端图标/展开逻辑不一致 | 逐 connector 搜 `Type:` 赋值，汇总到资源类型表 | connector/frontend owner（待定） |
| 新资源类型/字段映射的 UI 影响 | 目前只确认后端字段与接口 | 选择器、树展开、编辑回显可能失败 | 在 `DataSourceEditorDialog.test.ts` 补新类型用例；手工回归 | frontend owner（待定） |
| `SYSTEM_AES_KEY` 生产设置 | 代码默认未设置；`GetAESKey` 空值返回 nil（`crypto.go:19-20`）；未设置时 `ToJSON` 不加密（`datasource.go:553`） | 凭据可能以明文落库 | 检查部署 env/secret 管理；确认启动日志无缺失密钥告警 | platform-security owner（待定） |
| 手动同步并发导致游标覆盖 | `ManualSync` 无 `HasRunningSync`/TaskID（`datasource_service.go:505-544`）；`UpdateSyncState` 无 CAS（`datasource_repo.go:124-149`） | 两个同步重叠时游标可能 last-writer-wins（推断，待验证） | 并发触发两次手动同步，检查最终 `last_sync_cursor` 与 `sync_logs` | service/connector owner（待定） |
| `ReplaceKnowledgeFromDataSource` 事务边界 | `knowledge_datasource_replace.go:73` 存在替换入口，事务边界未在本次抽查中确认 | 替换过程中失败可能留下部分旧/新行 | 读 `ReplaceKnowledgeFromDataSource` 与 `persistKnowledgeForCreation`；或注入中途失败测试 | service owner（待定） |

### 10.2 表 B：已解决/已确认对照

| 原问题 | 结论 | 证据/符号 | 状态 |
|---|---|---|---|
| 单页失败水位措辞 | `markFailed` 保存空指纹但不调用 `advance`；Checkpoint 可持久化空指纹，watermark 不前进 | `sync.go:378-387` `markFailed`；`cursor.go:134-142` `spaceCursor.remember`；`cursor.go:149-157` `advance` | 已确认，无需待办 |
| 20%/5 删除安全阀 | 缺失 `>=5` 且 `>20%` 时跳过删除并告警，不计 `Failed` | `sync.go:487-524` `reconcileWith`；安全阀条件 `:507`；常量 `:41-42` | 已确认，无需待办 |
| `sync_schedule` 默认空 | `FindActive` 以 `sync_schedule != ''` 过滤，空值不参与定时调度 | `datasource_repo.go:166-177` `FindActive`；`types/datasource.go:93` `SyncSchedule` | 已确认，无需待办 |
| `pageInfo` 返回字段/format 行为 | `pageInfo` 请求 `/api/pages/info`，payload 含 `pageId` 与可选 `format`；要求 `data.id == pageID` | `client.go:561-574` `pageInfo`；端点 `:567` | 已确认，无需待办 |
| `exportPage` 解包条件 | 请求 `/api/pages/export`；拒绝 zip；body 为 JSON 信封时尝试 `itemEnvelope[string]` 解包；空 body 返回 `errEmptyPage` | `client.go:577-601` `exportPage`；端点 `:582`；解包 `:591-595` | 已确认，无需待办 |
| `renderPageMarkdown` 定义位置 | 本地 ProseMirror→Markdown 渲染器 | `markdown.go:26` `renderPageMarkdown` | 已确认，无需待办 |
| `maxConsecutiveIsolatedIngestFailures` 值 | 连续隔离失败上限为 10 | `datasource_service.go:1351` | 已确认，无需待办 |
| Checkpoint 计数口径 | `unsaved` 初始 1；`mutated` 递增后 `>=50` 触发，首次在第 49 次 mutated | `sync.go:20` `checkpointEvery=50`；`:87` `unsaved: 1`；`:161-167` `mutated` | 已确认，无需待办 |

### 10.3 去重对照

原第 9 节 10 项均移入 10.1 表 A，不再逐行列名。

## 附录：符号索引

| 符号 | 文件路径 | 职责 |
|---|---|---|
| `ConnectorTypeDocmost` | `internal/types/datasource.go:47` | 类型常量 `"docmost"` |
| `Connector` | `internal/datasource/connector/docmost/connector.go:20` | docmost 连接器实现 |
| `NewConnector` | `docmost/connector.go:23` | 构造器 |
| `Type` | `docmost/connector.go:26` | 返回注册类型 |
| `Validate` / `ValidateCredentials` | `docmost/connector.go:34/54` | 连通性校验 |
| `ListResources` | `docmost/connector.go:60` | 列 Space（当前仅顶层） |
| `ResolveResourceAncestors` | `docmost/connector.go:98` | 当前返回空 |
| `FetchAll` / `FetchIncremental` | `docmost/connector.go:114/130` | 批量抓取 |
| `FetchStream` / `FetchFullStream` | `docmost/connector.go:139/147` | 流式增量/全量 |
| `IsolatesItemIngestFailures` | `docmost/connector.go:30` | 单条失败隔离 |
| `runSync` | `docmost/sync.go:68` | 同步主流程 |
| `syncSpaceFull` / `syncSpaceIncremental` | `docmost/sync.go:213/227` | 全量/增量空间同步 |
| `walkSpace` / `syncPage` | `docmost/sync.go:262/306` | 遍历/单页同步 |
| `reconcileIncremental` / `applyTrash` | `docmost/sync.go:403/432` | 删除对账入口/trash 删除 |
| `reconcileByIDWalk` / `reconcileWith` | `docmost/sync.go:470/487` | 周期性 ID 对账/缺失页对账 |
| `markFailed` | `docmost/sync.go:378` | 保留空指纹以便重试 |
| `pageItem` / `failureItem` / `emitDeleted` | `docmost/sync.go:625/607/526` | 构造输出项 |
| `pageFingerprint` | `docmost/sync.go:694` | 变更指纹 |
| `pageURL` / `fileName` / `ancestorTitles` | `docmost/sync.go:651/662/677` | URL/目录/路径映射 |
| `renderPageMarkdown` | `docmost/markdown.go:26` | 本地 ProseMirror→Markdown |
| `parseConfig` / `parseResourceIDs` | `docmost/types.go:59/233` | 配置与选择校验 |
| `space` / `page` / `listEnvelope` | `docmost/types.go:254/274/353` | API 结构 |
| `cursor` / `spaceCursor` / `pageRecord` | `docmost/cursor.go:43/34/26` | 游标结构 |
| `prepareCursor` / `toSyncCursor` | `docmost/cursor.go:80/94` | 游标编解码 |
| `call` / `callJSON` / `networkError` | `docmost/client.go:195/311/183` | HTTP 调用与错误包装 |
| `login` / `authToken` / `httpError.Unwrap` | `docmost/client.go:119/102/50` | 认证 |
| `listSpaces` / `listChildPages` / `recentPages` | `docmost/client.go:457/487/528` | 分页列表 |
| `pageInfo` / `exportPage` / `listTrashPageIDs` | `docmost/client.go:561/577/606` | 正文/回收站 |
| `downloadImage` | `docmost/client.go:351` | 附件下载 |
| `assetInliner.inline` | `docmost/assets.go:75` | 图片内联 |
| `ProcessSync` | `internal/application/service/datasource_service.go:658` | Asynq 消费入口 |
| `processSyncStreaming` / `streamingFetch` | `datasource_service.go:1490/1471` | 流式消费 |
| `streamSyncHandler.Emit` / `Checkpoint` | `datasource_service.go:1399/1438` | 写入/检查点 |
| `applyFetchedItem` / `ingestItem` | `datasource_service.go:1090/1831` | 单条入库 |
| `CreateKnowledgeFromFile` | `internal/application/service/knowledge_create.go:27` | 创建 Knowledge |
| `updateSyncRunResult` | `datasource_service.go:1672` | 同步终态 |
| `UpdateSyncState` | `internal/application/repository/datasource_repo.go:124` | 游标持久化 |
| `ManualSync` | `datasource_service.go:505` | 手动触发 |
| `Scheduler.triggerSync` | `internal/datasource/scheduler.go:192` | 定时触发 |
| `ConnectorRegistry.Register/Get` | `internal/datasource/connector.go:196/208` | 注册/查找 |

## 一页版分享摘要

docmost connector 以 Space 为单位拉取 Docmost 页面，经 `FetchStream/FetchFullStream` 转为 Markdown `FetchedItem`，由 `streamSyncHandler` 写入知识库并投递解析任务。入口是 `ManualSync`/`scheduler` → `TypeDataSourceSync` → `ProcessSync`。已确认风险：单页失败为软失败、手动同步无并发去重、空正文会删除旧文档、指纹仅覆盖 title+content、同步任务重试耗尽不更新 Knowledge 状态。
