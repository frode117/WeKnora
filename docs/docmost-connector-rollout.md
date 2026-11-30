# Docmost Connector 落地说明

> 面向团队同步 | 状态：**代码已完成，构建/单测通过，Docmost 0.98 实测验证通过**
> 适用仓库：`WeKnora` | 目标 Docmost 版本：0.97+（0.98 已实测：正文、图片、附件、容器页）

**文档分工**：本文负责**落地操作**（配置、同步表现、报错排障、上线验收）。

| 想了解 | 看 |
| --- | --- |
| 为什么这样设计、为什么不选 MCP、工时与追加项 | 《docmost-connector-design.md》 |
| 代码在哪、调用链、字段映射、怎么扩展、哪些还没验证 | 《docmost-connector-implementation.md》 |

---

## 1. 一页结论

WeKnora 现在可以把 Docmost 空间作为知识库数据源接入：选空间 → 全量导入（正文 + 图片）→ 增量更新 → 删除同步，全链路已实现。

**技术路线：原生 Go Connector 直连 Docmost REST API，不依赖 `docmost_mcp`。**

原因：MCP 方案虽然能省一点开发量（PoC 约 3~4 人日），但要多维护一个 Python 服务、正文转换不走 Docmost 官方语义、没有回收站能力、且工具契约无版本管理。原生 Connector 把这些代价一次性消掉，长期跟随官方 API 演进。

**当前状态**

| 项 | 状态 |
| --- | --- |
| 后端 Connector（8 个实现文件 / 2903 行） | ✅ 已完成（含图片同步、容器页处理） |
| 框架接线（类型、注册表、容器、去重） | ✅ 已完成 |
| 前端（表单、官方图标、渠道标签、6 语言文案） | ✅ 已完成 |
| 单元测试 + httptest 端到端用例（3 个文件 / 827 行） | ✅ 已编写并执行 |
| `go build ./...` / `go vet` / `go test` 实际执行 | ✅ 已通过 |
| 现网验证（Docmost 0.98，本地 Docker 容器） | ✅ 已执行：332 页 → 275 条入库、0 条失败、391 张图片内联 |

---

## 2. 交付内容

### 2.1 后端：`internal/datasource/connector/docmost/`

8 个实现文件 + 3 个测试文件：

| 文件 | 职责 |
| --- | --- |
| `connector.go` | 接口实现与资源列举 |
| `types.go` | 配置解析与校验、Docmost 响应结构、分页信封、时间解析、正文类型判定 |
| `client.go` | 登录换 token、401 单次重登、429/5xx 退避、7 个 API 端点 + 附件下载 |
| `sync.go` | 全量流式遍历、增量候选、删除对账、checkpoint、空页面处理 |
| `assets.go` | 图片引用提取、鉴权下载、去重与预算控制、data URI 内联 |
| `markdown.go` | ProseMirror → Markdown 转换器（表格、代码块、callout） |
| `cursor.go` | 游标编解码、版本迁移、容量上限 |
| `errors.go` | 稳定错误码与 `errors.Is` 分类 |
| `docmost_test.go` / `assets_test.go` / `body_test.go` | 配置与游标、图片内联矩阵、空页面与陈旧清理 |

> 逐符号位置、行号与调用链见《docmost-connector-implementation.md》附录。

**实现的接口**

- `datasource.Connector`（必需）
- `datasource.FullStreamingConnector`（流式全量，避免大空间 OOM）
- `datasource.ItemFailureIsolatingConnector`（单页失败不阻塞整个空间）
- `ValidateCredentials`（“测试连接”走真实 `login + listSpaces`，不做假探测）

### 2.2 框架接线（6 处）

| 文件 | 改动 |
| --- | --- |
| `internal/types/datasource.go` | 新增 `ConnectorTypeDocmost = "docmost"` |
| `internal/types/knowledge.go` | 新增 `ChannelDocmost`，文档可标记来源渠道 |
| `internal/datasource/connector.go` | 元数据注册：名称、描述、`priority 15`、能力位；新增可选接口 `EmptyPageRecorder` |
| `internal/container/container.go` | 注册到 Connector Registry |
| `internal/application/service/knowledge_create.go` | 纳入 source-identity 去重（同一页面不重复建条目） |
| `internal/application/service/datasource_service.go` | `streamSyncHandler` 实现 `EmptyPageRecorder`，空正文条目计入 `total`/`skipped` |

### 2.3 前端

- 图标使用 Docmost 官方 `app-icon-192x192.png`（取自其 `public/icons`），替代早期手绘占位 SVG
- `DataSourceEditorDialog.vue`：4 个凭据字段、4 个同步设置（含“同步页面图片”开关；`max_inline_image_bytes` 仅配置文件可调）、空间选择校验
- 5 处渠道标签：`doc-content.vue`、`DocumentInfo.vue`、`DocumentCardView.vue`、`DocumentListView.vue`、`KnowledgeBase.vue`
- 6 种语言（en-US / zh-CN / zh-TW / ja-JP / ko-KR / ru-RU）：配置文案、引导步骤、`syncError` 文案、渠道名称
- `localeKeyAudit.test.ts`：新增 Docmost 用例，防止文案被裁剪

> 变更规模：26 个已跟踪文件（+416 / −19）+ 9 个新文件；后续两次追加：图片同步 + 官方图标、容器页修复。

---

## 3. 配置项（管理员视角）

### 3.1 凭据

| 字段 | 必填 | 说明 |
| --- | --- | --- |
| `base_url` | 是 | 如 `https://docmost.example.com`，支持带部署前缀；禁止内嵌账号密码 |
| `email` | 二选一 | 服务账号邮箱 |
| `password` | 二选一 | 服务账号密码，加密存储 |
| `api_key` | 二选一 | 预留能力。Docmost OSS 版目前没有签发端点，暂不可用 |

> 凭据自动 AES-GCM 加密，接口返回时脱敏。

### 3.2 同步设置

| 设置 | 取值 | 默认 | 说明 |
| --- | --- | --- | --- |
| `parse_mode` | `markdown` / `export` / `local` | `markdown` | 正文获取方式，见 3.3 |
| `folder_mode` | `none` / `space` / `tree` | `none` | 仅为文件命名/落目录服务，不做内容过滤 |
| `include_archived` | bool | `false` | 是否同步归档空间 |
| `inline_images` | bool | `true` | 是否下载页面图片并内联（见 3.4），关闭后只同步文字 |
| `max_inline_image_bytes` | int | `10485760`（10MB） | 单图上限，允许 64KB~10MB；与下游解析器上限一致 |

### 3.3 `parse_mode` 三档

| 模式 | 数据来源 | 适用场景 | 代价 |
| --- | --- | --- | --- |
| `markdown`（默认） | `POST /api/pages/info` + `format=markdown` | 生产推荐 | 需 Docmost 0.97+ |
| `export` | `POST /api/pages/export` | 排障兜底 | 每页写一条导出审计日志，受 `export.disabled` 限制 |
| `local` | `pages/info` 原始 ProseMirror JSON + 本地转换 | 老版本兼容 | 转换器精度依赖节点覆盖度 |

**为什么默认不是 `export`**：`export` 会逐页产生导出审计记录，空间大时会污染租户审计流水；且需要额外导出权限。

### 3.4 图片同步（`inline_images`）

Docmost 正文里的图片是私有附件引用 `/api/files/<attachmentId>/<name>`，匿名拿不到，直接入库就是死链。connector 的处理方式：

1. 只在**同源**范围内改写（相对路径、协议相对、同 origin 绝对地址），外链一律不动；
2. 用会话凭据（Bearer + 同名 cookie）`GET` 下载，401 时重登一次；响应必须是 `image/*`，HTML 登录页会被拒绝；
3. 按附件 ID 去重、并发 4，转成 `data:<mime>;base64,` 内联回 Markdown；
4. 下游 `docparser` 的现有图片流水线接管：落文件存储 → 正文改写为 `local://…`（`STORAGE_TYPE=local`）→ 生成图片描述 chunk。**connector 不直接写文件服务**。

**预算是硬约束**（与下游 `maxRemoteImages` 对齐，否则超出的 base64 会被下游丢弃并永久留在正文里）：

| 限制 | 值 | 说明 |
| --- | ---: | --- |
| 单页图片数 | 30 | 超出的图片保持原引用 |
| 单页内联总字节 | 50MB | 防止图片密集页撑爆同步载荷 |
| 单图字节 | 10MB（可配） | 超过则跳过 |
| 跨页缓存 | 64MB | 同图多页引用不重复下载，超限整体清空 |

**失败降级**：任何一张图失败（404、非图片、超限、跨域重定向）都只打一条 `[Docmost] image <uuid> skipped reason=…` 警告，**保留原 src，绝不让页面失败，也不写占位符**——占位符会改变内容指纹，导致每次失败都触发一次无意义的重新嵌入。

---

## 4. 同步行为

### 4.1 数据模型

- **资源粒度 = 空间**（`Resource.Type = "wiki_space"`，扁平列表，无父子层级）
- **知识单元 = 页面**，`ExternalID = page UUID`
- 页面重命名/移动不改变 `ExternalID`，因此不会重建知识条目，只更新路径元数据

### 4.2 全量同步

DFS 流式遍历页面树，边遍历边产出，不在内存里堆整棵树。

| 参数 | 值 | 目的 |
| --- | --- | --- |
| `checkpointEvery` | 50 项 | 超时/中断最多丢 50 项进度 |
| `maxTraversalDepth` | 256 | 防御异常深的树 |
| `maxTraversalPages` | 200000 | 防御环状引用导致的死循环 |

### 4.3 增量同步

Docmost 的 `/api/pages/recent` **没有 `since` 参数**，只能按 `updatedAt` 倒序翻页。因此：

1. 从游标 `watermark` 起倒序翻页，遇到早于 watermark 的页面即停；
2. 回看窗口 **overlap 10 分钟**，吸收协同编辑导致的 `updatedAt` 滞后；
3. 每页计算 **SHA-256 内容指纹**，指纹未变则跳过，避免重复嵌入；
4. 翻页预算 **4000 页/空间**，超预算降级为全量（并记录告警）。

> 只靠时间戳会漏改，只靠全量会白烧 embedding 成本，所以是“时间窗 + 指纹”双保险。

### 4.4 删除同步（三条通道）

| 通道 | 触发 | 说明 |
| --- | --- | --- |
| trash 列表 | 每轮增量 | 需账号有 `Edit` 权限；无权限时自动降级 |
| ID 对账 | 每 24 小时 | 全量拉取现存页面 ID，与游标比对 |
| 空间消失 | 每轮 | 空间不可见时，其下所有页面标记删除 |

**安全阀**：单轮删除比例超过 **20%** 且数量 ≥ **5** 时中止并告警，避免权限异常导致误删整库。列表请求失败与“列表为空”严格区分——失败绝不当作删除。

### 4.5 单页失败隔离

单页读取失败不影响同空间其他页面，失败项写入 `SyncItemError`，携带稳定错误码，前端可本地化展示。

### 4.6 空页面（容器页）处理

Docmost 里大量页面是**容器页**：只放一个“子页面列表”块或空段落（如 `主機/Server`、`各部門相關`、`MSI AI Platform`）。服务端把它们渲染成**空字符串**。三种情况区分处理：

| 场景 | 处理 | 统计 |
| --- | --- | --- |
| 从来就没有正文 | 跳过，不建条目 | 计入 `skipped`，日志 `pages_without_body=N` |
| 以前有正文、现在被清空 | **先发删除项**删掉知识库里的旧文档，再记空指纹 | 计入 `deleted` + `skipped` |
| 清空后又写回内容 | 指纹变化 → 正常更新，文档重建 | 计入 `updated` |

两个细节：

- **不能只看“markdown 为空”就跳过**：服务端序列化器会丢弃它不认识的节点，所以空 markdown 时会再用 `format=json` 读一次 ProseMirror 正文本地渲染。**纯图片页正是靠这条路径保住的**（markdown 为空、JSON 里有 image 节点）。
- **“曾经有正文”以游标里的非空指纹为准**：上次失败过的页面指纹是空的，不会被误删。

### 4.7 图片与正文的相互关系

图片内联发生在正文渲染之后、指纹计算之前，所以：

- 页面新增/更换图片 → 内容指纹变化 → 正常更新；
- 图片临时下载失败 → 保留原引用 → 指纹不变 → 不会产生无意义的重复嵌入；
- 下游把 data URI 落盘并改写为 `local://` 后，检索与问答里都能引用到图。

---

## 5. 错误码与排障

| 错误码 | 含义 | 处理建议 |
| --- | --- | --- |
| `docmost_auth_failed` | 账号密码被拒绝 | 检查账号是否禁用/改密 |
| `docmost_permission_denied` | 无该页面读权限 | 给服务账号加空间成员 |
| `docmost_not_found` | 页面已删或链接失效 | 通常下一轮会自动清理 |
| `docmost_rate_limited` | 触发限流 | 已自动退避，持续出现需降并发 |
| `docmost_server_error` | Docmost 5xx | 查 Docmost 服务端日志 |
| `docmost_page_too_large` | 单页超限 | 拆分页面或调大上限 |
| `docmost_invalid_response` | 非空正文的结构无法解析 | 核对 Docmost 版本兼容性；空正文不再走此码 |
| `docmost_empty_page` | 页面无可索引正文 | 保留码位；现已改为**跳过**，不再作为失败上报 |
| `docmost_ssrf_blocked` | 被 SSRF 策略拦截 | 将内网地址加入 `SSRF_WHITELIST_EXTRA` |
| `docmost_fetch_failed` | 其他抓取失败 | 查服务端日志中的原始状态码 |

**图片问题不会产生错误码**：单图失败只写一条服务端警告，按 `reason` 区分——`download_failed`（404/会话）、`not_an_image`（拿到 HTML 登录页）、`oversize`（超 10MB 或配置值）、`page_budget`（单页超 30 张/50MB）、`cross_origin_redirect`（跳到了 base path 之外）。

**最常见的三个坑**

1. **内网地址被 SSRF 拦截**：Docmost 常部署在 `172.18.x` 等内网段，必须加入 `SSRF_WHITELIST_EXTRA`，否则“测试连接”直接失败。
2. **服务账号缺 `Edit` 权限**：会导致 trash 通道不可用，删除同步退化到 24 小时一次的 ID 对账，时效变差但不丢数据。
3. **容器页看起来“没同步”**：只含子页面索引或空段落的页面本来就没有正文，会以 `skipped` 计数（日志 `pages_without_body`），不是丢数据。若某页曾经有正文后被清空，会先删除旧文档再跳过。

---

## 6. 安全设计

- `base_url` 强制走 `ValidateConnectorBaseURL`，禁止内嵌凭据、禁止非 http(s)；
- 所有请求经 SSRF 安全客户端，重定向仅允许同源；
- 凭据含控制字符直接拒绝；
- 响应体读取上限 64MB，防止恶意大响应打爆内存；
- 401 只重登一次，避免密码错误场景下无限重试；
- 启用 MFA 的账号直接拒绝并给出明确提示（connector 不支持交互式二次验证）；
- 错误信息对外只暴露稳定错误码，原始状态码与响应体仅进服务端日志。

**图片下载的额外约束**

- 只为**同源**引用发出请求，第三方图片原样保留，凭据不会外发；
- 会话 cookie 只在“账号密码登录”模式下附带，`api_key` 模式下绝不把密钥当 cookie 发；
- 下载后校验 `Content-Type`（空/`octet-stream` 时按字节嗅探），HTML 登录页不会被当成图片入库；
- 单图读取上限 10MB（可配、硬顶 10MB），且重定向后的 URL 必须仍在配置的 base path 内。

---

## 7. 测试情况

**已覆盖（3 个测试文件 / 827 行，已实际执行）**

- 配置解析：缺字段、二选一校验、非法枚举、控制字符、整数型设置越界拒绝
- 游标：版本迁移、scope 变更失效、容量溢出、watermark 单向推进、空 map 兜底
- 内容指纹：同内容不同时间戳判定为未变更
- 端到端（httptest 假 Docmost）：全量 2 页 → 页面进垃圾桶 → 增量报 1 条删除 → 登录仅发生 1 次
- 图片内联：同源相对/绝对路径、外链不动、附件去重（2 次引用只下载 1 次）、非图片响应、超页预算（35 张只内联 30 张）、超单图上限、401 后重登一次
- 空页面：空串/`null` 认领为正文、ProseMirror 对象不被认领、`renderPageMarkdown("")` 归为空页、JSON 有正文时不误跳、**有正文→变空→恰好发一次删除**、从未有正文→不发删除

**实际执行结果**

```bash
go build ./...                                                    # 通过
go vet ./internal/datasource/... ./internal/application/service/  # 通过
go test ./internal/datasource/connector/docmost/                  # 通过
go test ./internal/application/service/ -run 'DataSource|Sync'     # 通过
```

**现网实测（Docmost 0.98，本地 Docker，本地磁盘存储）**

| 项 | 结果 |
| --- | --- |
| `pages/info?format=markdown` | 普通页面返回 Markdown 字符串；容器页返回空串 |
| `GET /api/files/<id>/<name>` | 带 Bearer 直接返回图片流，无 302、无对象存储跳转 |
| 两个真实空间全量（332 页） | 275 条入库、**0 条失败**、57 个容器页跳过，约 20 秒 |
| 图片 | 96 个页面、391 张附件内联成功；1 张因源附件已从 Docmost 删除而按预期降级 |

> 修复前这 57 页每轮都报 `docmost_invalid_response`（17%），根因是空正文被当作 ProseMirror JSON 解析；修复后统一按“跳过”处理。

---

## 8. 上线前 Checklist

| # | 事项 | 负责 | 状态 |
| --- | --- | --- | --- |
| 1 | CI 跑通 `go build ./...` + connector 单测 | 后端 | ✅ 本机已通过（`build`/`vet`/`test` 三件套） |
| 2 | 探针：`login` / `spaces` / `sidebar-pages` / `pages/info?format=markdown` / `pages/trash` 实际返回码 | 后端 | ✅ 已完成（0.98 本地容器） |
| 3 | 确认服务账号是否有 `Edit`（决定删除走 trash 还是对账） | 运维 | ☐ |
| 4 | 内网 Docmost 地址加入 `SSRF_WHITELIST_EXTRA` | 运维 | ✅ 已加入 `127.0.0.1` / `localhost`（容器部署在宿主） |
| 5 | 准备一个含嵌套页面、表格、代码块、图片的测试空间 | 测试 | ✅ 已在真实空间验证（96 页含图） |
| 6 | 验证中文标题文件名落盘与去重 | 测试 | ☐（实际库中标题含中文/斜杠/括号，同步正常） |
| 7 | 前端 `pnpm build` + i18n 审计用例通过 | 前端 | ✅ `check-i18n` + `vue-tsc` 通过 |
| 8 | 灰度一个真实空间，观察一轮全量 + 两轮增量 | 全员 | ◐ 连接器层已完成全量实跑；应用层灰度待执行 |

**探针参考命令**

```bash
# 1) 登录
curl -s -X POST "$BASE/api/auth/login" \
  -H 'Content-Type: application/json' \
  -d '{"email":"'"$EMAIL"'","password":"'"$PASSWORD"'"}'

# 2) 空间列表（带 Bearer）
curl -s -X POST "$BASE/api/spaces" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"limit":25}'

# 3) Markdown 正文（确认 content 是字符串而非 JSON 对象；容器页会是空串）
curl -s -X POST "$BASE/api/pages/info" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"pageId":"'"$PAGE_ID"'","format":"markdown"}'

# 4) 附件下载（确认返回 image/* 而不是登录页 HTML；本地磁盘存储不应有 302）
curl -s -o /tmp/probe.png -w '%{http_code} %{content_type}\n' \
  "$BASE/api/files/$ATTACHMENT_ID/$FILE_NAME" -H "Authorization: Bearer $TOKEN"
```

---

## 9. 已知限制

| 限制 | 影响 | 后续方案 |
| --- | --- | --- |
| 文件附件（PDF/docx 等）仍以链接形式保留 | 正文里是 `[name](/api/files/…)` 或 `<div data-type="attachment">`，不参与检索 | 需新增附件子项与下载链路（图片已完成） |
| 单页图片上限 30 张 / 50MB | 超出部分保留原引用（不可见） | 可评估调高下游 `maxRemoteImages` 与页预算 |
| 容器页不入库 | 目录页本身检索不到，但子页标题已带完整路径 | 如需“目录页可检索”，可加 `container_pages=index` 开关 |
| 增量依赖 `recent` 倒序翻页 | 变更量极大时降级全量 | 等 Docmost 提供 `since` 参数 |
| 归档空间默认不同步 | 需手动开启 | 已提供开关 |
| MFA 账号不支持 | 只能用服务账号 | 等 Docmost 提供 API Key 签发 |
| 页面级选择未开放 | 只能按空间同步 | v1 有意为之，页面移动会让选中语义变脆 |

---

## 10. 后续演进

1. **API Key 支持**：Docmost 一旦开放签发端点，`api_key` 分支即可启用，去掉账号密码依赖；
2. **文件附件实体**：PDF/docx 等以子项形式单独入库（图片已通过内联解决），正文引用改写为本地地址；
3. **页面级选择**：用 `pages/breadcrumbs` 回填祖先链，支持只同步某个子树；
4. **增量优化**：若 Docmost 增加时间过滤参数，可去掉 4000 页预算与降级逻辑；
5. **目录页可选入库**：`container_pages=index` 时把子页标题清单生成一篇轻量文档，注意子页增删不改父页 `updatedAt`，需配合定期全量。

---

## 附录：Docmost API 依赖清单

| 用途 | 端点 | 关键参数 |
| --- | --- | --- |
| 登录 | `POST /api/auth/login` | `email` / `password` → JWT |
| 空间列表 | `POST /api/spaces` | `limit` / `cursor` |
| 页面树 | `POST /api/pages/sidebar-pages` | `spaceId` / `pageId` / `limit≤100` |
| 页面正文 | `POST /api/pages/info` | `pageId` / `format=markdown` |
| 页面导出 | `POST /api/pages/export` | `pageId` / `format=markdown` |
| 附件下载 | `GET /api/files/{fileId}/{fileName}` | 需 Bearer JWT；本地磁盘存储直接返回字节流 |
| 最近变更 | `POST /api/pages/recent` | `spaceId` / `limit`（**无 since**） |
| 回收站 | `POST /api/pages/trash` | `spaceId`（**需 Edit 权限**） |

统一响应信封：`{ "data": { "items": [...], "meta": { "limit", "hasNextPage", "nextCursor" } } }`
