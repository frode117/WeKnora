# 本 fork 对上游文件的改动登记

规则：KM 扩展只新增文件（`internal/ext/km/`、`frontend/src/ext/km/`、`docs/ext/`、`scripts/km-*`）。不得不改上游文件时，每处改动在此登记。新增改动必须同步更新本表，合并上游后运行 `scripts/km-verify.sh`。

基线：上游 `Tencent/WeKnora` 分支 `main`；本地维护分支 `feat/km-ext`。不向上游提交。

## 后端（与上游的全部差异）

| 文件 | 改动 | 原因 | 合并时检查 |
|---|---|---|---|
| `internal/container/container.go` | 1 行 import + 1 行 `km.RegisterConnectors(registry)` | 注册 KM connector | 注册函数末尾调用仍在 |
| `internal/application/service/knowledge_create.go` | `usesSourceIdentityDuplicateCheck` 的 `default` 分支改为 `km.SourceIdentityDedupe(channel)` + 1 行 import | Docmost 按来源身份去重，否则同一页面会重复入库 | 上游若重写该函数，须保留对 `km` 的回退判断 |
| `internal/application/service/datasource_service.go` | 为 `streamSyncHandler` 增加 `RecordEmptyPage()` 方法（7 行） | 统计被跳过的容器页，使同步日志总数一致 | 方法仍在，且 `h.result` 字段名未变 |

已不再修改：`internal/types/datasource.go`、`internal/types/knowledge.go`、`internal/datasource/connector.go`（Docmost 的类型常量与元数据已移入 `internal/ext/km`，元数据在 `init()` 中写入 `ConnectorMetadataRegistry`）。

## 前端

Docmost 的表单字段、校验与设置面板已移到 `frontend/src/ext/km/`（`docmost.ts`、`DocmostSettings.vue`）。

| 文件 | 改动 |
|---|---|
| `views/knowledge/settings/DataSourceEditorDialog.vue` | 约 19 行：1 个 import 区块、connectorDefs 中 1 行、凭据校验 5 行、选择校验 4 行、模板中 1 个组件。提示文案必须保留字面量 `t('datasource.docmost.…')`，i18n 裁剪审计只识别字面量 |
| `views/knowledge/settings/datasourceIcons.ts` | 1 行 import + 1 行映射 |
| `views/knowledge/KnowledgeBase.vue`、`components/DocumentListView.vue`、`components/DocumentCardView.vue`、`components/doc-content.vue`、`views/chat/components/tool-results/DocumentInfo.vue` | 各 1 行渠道名称 |
| `i18n/locales/*/datasource.ts`、`knowledge.ts`（6 种语言） | Docmost 文案；`localeKeyAudit.test.ts` 要求所有语言键一致，不能只写部分语言 |
| `i18n/localeKeyAudit.test.ts` | 1 个 Docmost 测试用例 |
| `assets/img/datasource-docmost.*` | 新增图标 |

合并上游后若这些文件冲突，保留上游内容后重新加上述行即可。

## GitLab

使用上游自带的 `internal/datasource/connector/gitlab/`，未做任何修改。
