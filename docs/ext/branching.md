# 分支管理方案

目标：方便合并上游最新更新；合并与验证不影响正在运行的本地开发；随时可回退。
前提：不向上游提交，KM 扩展只在自己的 fork（`origin` = `frode117/WeKnora`）和本地维护。

## 1. 分支与职责

| 分支 | 作用 | 规则 |
|---|---|---|
| `main` | 上游镜像（跟踪 `upstream/main`） | 只允许 `git merge --ff-only upstream/main`，永不提交本地改动 |
| `feat/km-ext` | **KM 基线**，日常开发和生产构建的来源 | 只通过 `--no-ff` 合并进入：上游升级分支、功能分支。不 rebase，不强推 |
| `km/<topic>` | 单个功能，如 `km/mindmap`、`km/outlook` | 从 `feat/km-ext` 切出，完成后合回，合并后删除 |
| `km/upgrade-<ref>` | 一次上游升级演练 | 由 `scripts/km-upgrade.sh` 创建，在独立 worktree 中，验证通过后才合入基线 |
| `feat/docmost-connector` | 旧分支，已被 `feat/km-ext` 完全包含 | 迁移完成后可删除（见 §5） |

说明：Git 不允许同时存在 `feat/km-ext` 和 `feat/km-ext/x`，所以功能分支用 `km/` 前缀。

## 2. 为什么用 merge，不用 rebase

- `feat/km-ext` 是长期分支，且会推送到 fork 备份；rebase 会改写历史，每次都要强推，并且让已有的升级记录失效。
- merge 每次升级只产生一个合并提交，冲突只解决一次，`git rerere`（已在本仓库开启）会记住解决方式，下次同样冲突自动复用。
- 回退简单：直接重置到升级前的标签。
- 上游文件改动已压缩到约 24 个文件（见 `upstream-touchpoints.md`），merge 冲突面很小。

## 3. 升级流程（不影响本地开发）

原则：**升级永远在独立 worktree 里做**。你正在运行 `make dev-app` 的工作目录不会被切换分支、不会被改动文件。

```bash
scripts/km-upgrade.sh                 # 合并 upstream/main
scripts/km-upgrade.sh v0.9.2          # 或合并某个 release tag
```

访问 GitHub 需要代理时，先在终端 `export http_proxy=http://127.0.0.1:7897 https_proxy=http://127.0.0.1:7897`（脚本使用当前环境的代理设置）。

脚本做的事：
1. `git fetch upstream --tags`；
2. 给当前基线打备份标签 `km-base-<日期时间>`；
3. 在 `../WeKnora-km-upgrade` 新建 worktree 和分支 `km/upgrade-<ref>`，从 `feat/km-ext` 切出；
4. 在该分支里合并目标 ref；有冲突则停下，并提示冲突文件与处理办法；
5. 运行 `scripts/km-verify.sh`（构建、vet、测试、触点检查，设置了 `KM_TEST_BASE_URL` 时含越权测试）；
6. 打印后续步骤，不自动合入基线。

通过后人工合入基线：

```bash
git switch feat/km-ext                      # 在主工作目录；先停掉 dev 后端
git merge --no-ff km/upgrade-<ref>          # 基线是升级分支的祖先，通常可以快进
git worktree remove ../WeKnora-km-upgrade && git branch -d km/upgrade-<ref>
```

冲突处理：只会出现在 `upstream-touchpoints.md` 登记过的文件。原则是**保留上游内容，再按登记表补回我们的几行**，最后跑 `km-verify.sh`（它会检查触点是否仍在）。

## 4. 对本地开发的影响与注意事项

- 本地开发留在 `feat/km-ext`（或 `km/<topic>`）。升级期间主工作目录不变，`make dev-app` 不受影响。
- **数据库迁移是单向的。** 上游升级常带新迁移（例如 `000138_…`）。dev 后端用升级后的基线重启时会自动执行，无法回退。切换前先备份开发库：
  ```bash
  docker exec WeKnora-postgres-dev pg_dump -U postgres -Fc WeKnora > ~/backups/weknora-$(date +%F-%H%M).dump
  ```
  回退代码到 `km-base-*` 标签时，需要同时恢复这份备份。
- worktree 没有未跟踪文件（`.env`、`.env.local`、`certs/`、`node_modules`）。`km-verify.sh` 只做后端构建与测试，不需要它们；前端检查需要时在基线切换后再运行。
- 未跟踪的 `Dockerfile.custom`、`docker-compose.override.yml` 含本地代理，保持未跟踪，不进入任何分支。
- 前端内存：`vue-tsc`、`vite build` 需要 `NODE_OPTIONS=--max-old-space-size=6144`。

## 5. 日常操作

```bash
# 同步官方镜像（不影响任何功能分支）
git fetch upstream --tags
git switch main && git merge --ff-only upstream/main && git switch -        # 或在 worktree 中操作

# 新功能
git switch feat/km-ext && git switch -c km/mindmap
# ...开发、提交...
git switch feat/km-ext && git merge --no-ff km/mindmap && git branch -d km/mindmap

# 备份到自己的 fork（不是上游）
git push origin feat/km-ext
```

提交规范：沿用 Conventional Commits，扩展相关用 `ext(<范围>)`，例如 `feat(ext/km): …`。每个新增的上游文件改动，同一提交内更新 `docs/ext/upstream-touchpoints.md`。

## 6. 节奏与升级目标

| 场景 | 升级到 | 频率 |
|---|---|---|
| 生产（DGX Spark） | 上游 **release tag** | 每个 release 评估一次 |
| 开发预览 | `upstream/main` | 每 2–4 周，或需要某个修复时 |

生产镜像必须从带标签的基线提交构建：基线通过验证后打标签 `km-v<上游版本>-<序号>`，镜像与该标签对应，并记录 digest。

## 7. 回退

```bash
git switch feat/km-ext
git reset --hard km-base-<升级前的标签>     # 本地基线回退（仅限尚未推送或可强推的备份分支）
```

已推送的基线不要强推；用 `git revert -m 1 <合并提交>` 回退一次升级。数据库按 §4 恢复备份。

## 8. 迁移旧分支（一次性）

`feat/docmost-connector` 是 `feat/km-ext` 的祖先，内容已完全包含。

```bash
git push origin feat/km-ext                  # 推送到自己的 fork 备份
git push origin --delete feat/docmost-connector   # 确认后删除远端旧分支
git branch -d feat/docmost-connector
```
