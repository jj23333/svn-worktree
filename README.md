# svn-worktree

`svn-wt` 让多个需求在独立的本地 Git Worktree 中开发，共用一个 SVN 主工作副本。每个任务从主工程当前的文件状态开始，可以经历多轮开发、测试和返工。由你决定何时合回本地，以及何时使用原生 SVN 提交。

## 开始使用

在 x86-64 Linux 或 WSL2 上，进入项目根目录运行 `make build`，即可生成静态二进制 `./svn-wt`。构建需要 Go 1.23 或更高版本、C 编译器、静态 libc 和 Make。

运行时需要 Git、SVN 客户端和 GNU Coreutils。SQLite 已编入二进制。已有 Python 版工作区沿用原来的配置、私有 Git 仓库和 SQLite 数据，直接在原工作副本中运行新版命令即可。

把本工具的目录加入 `PATH`，在已有的 SVN 工作副本中执行以下命令。也可以用 `--project /path/to/wc` 指定主工程。

```sh
svn-wt init
svn-wt add login
svn-wt add bag
svn-wt path login
```

让不同 Agent 进入对应的任务目录，在里面开发并运行该项目原有的测试。各任务使用自己的工作文件、Git 分支和暂存区。项目需要的端口和数据库沿用项目自身的配置。

```sh
# 在 login 的测试和审查通过后记录本轮工作文件及 SVN 属性
svn-wt checkpoint login -m "第一轮登录功能通过测试"
svn-wt check login
svn-wt merge login --dry-run

# 你明确要求合回时执行
svn-wt merge login
svn status
svn diff
```

如果人工验收发现问题，执行 `svn-wt resume login`，回原工作区修改并测试，创建下一个检查点，再次执行 `svn-wt merge login`。第二次合并以该任务上次已合入的检查点为基线，保留主工程中能够三方合并的其他改动。

人工验收通过后，在**主 SVN 工程**执行 `svn commit`。若要单独提交登录需求，先合回并提交登录需求，再合回背包需求。原生 SVN 会按你选择的提交范围处理主工程中原有的改动。提交完成后，执行 `svn-wt archive login` 确认归档，`svn-wt remove login` 回收工作目录。归档是使用者对验收和提交的确认，已登记的检查点仍保存在私有仓库中。

## 项目范围和共享规范

`svn-wt init` 和 `svn-wt config` 会打印 TOML 配置文件的绝对路径。默认 `include = ["."]`，导入整个项目，包含已跟踪文件、已有本地改动、待添加文件、未版本化文件和 SVN 忽略的普通文件。可通过 `exclude` 排除本地缓存、配置或构建产物。配置按任务创建时的值保存。

```toml
include = ["service", "lualib", "tests"]
exclude = ["tests/output", "service/*.log"]
shared = ["AGENTS.md", ".agents/skills", "docs/开发规范"]
```

`include` 和 `shared` 接受项目相对目录或文件，取两者的并集。`exclude` 支持路径及通配符，匹配目录时排除其子树。版本管理目录、嵌套工作副本和 SVN externals 位于导入边界之外。指向工作区外部的符号链接会报告具体路径，可按项目需要调整范围。

主工程是共享规范的来源。每个工作区使用独立副本，Agent 可以在任务里验证对规范的修改。合回之前，这些修改只在该任务中可见。有活动任务时，工具为每个项目启动一个本地同步进程，大约每两秒检查一次共享路径。主工程里的更新会同步到各任务尚未各自修改的文件。任务内已改动的同名文件会保留，合回时执行冲突检查。同步来的内容不会计入该任务的开发增量。

`svn-wt shared sync` 可立即同步并查看更新和跳过的文件，也可以附加任务名。`shared watch` 提供前台运行方式。后台进程在该项目的活动任务全部归档后退出。重启系统后可通过 `svn-wt init` 或 `resume` 恢复自动同步。

## 合并、冲突和撤回

`check` 和 `merge --dry-run` 使用相同的预演逻辑，输出将要写回的实际文件差异、属性变化和 SVN 操作。只有已创建检查点且工作区与检查点一致时才能合回。普通文本使用 Git 三方合并。新增、删除、目录、原生 SVN 移动、可执行位、符号链接和属性操作会在临时副本中预演。第一次合并的基线是任务创建时主工程的快照，本地原有修改不会被重复应用。

Git 能识别的文件重命名会映射为本地 `svn move`，保留 SVN 历史和属性。对于移动同时大幅改写、Git 无法识别为重命名的文件，预览中会显示删除和新增。可以先单独记录并合入移动，再记录内容重写。可通过 `svn-wt propset TASK 路径 属性 值` 和 `propdel TASK 路径 属性` 修改任务的 SVN 属性。可执行位和符号链接直接通过文件操作表达。

合并预检遇到冲突会列出路径并停止。对于内容冲突，可在任务里对照**当前主工程文件**编辑出包含双方有效改动的完整结果，运行测试并创建检查点。然后登记你已核对的主工程文件版本。

```sh
svn-wt checkpoint login -m "已整合人工修改并通过测试"
svn-wt check login --json
svn-wt resolve login lualib/player.lua --against <check报告的对象ID>
svn-wt merge login --dry-run
svn-wt merge login
```

`resolve` 只登记当前检查点对该文件的解决结果。主工程文件后续又有修改、任务创建新检查点，或者合并基线变化时，需要重新核对。路径类型、目录结构和 SVN 调度冲突会列出受影响路径，需先协调相应改动。

```sh
svn-wt history
svn-wt rollback 2 --dry-run
svn-wt rollback 2
```

撤回以合并批次为单位，同一任务从最近一次合并开始。文本修改采用反向三方合并。结构变更、SVN 状态或内容存在无法安全处理的重叠时会停止。撤回成功后可以继续修改或重新合回。远程已提交的历史由原生 SVN 管理。

## 状态、存储和恢复

`svn-wt list` 查看任务，`status TASK` 区分未记录和待合入的变更，`diff TASK` 查看相对上次合入状态的工作差异。命令支持 `--json`，错误以非零退出码返回。

在主工程同级的 `.svn-worktrees/<工程名>-<路径标识>/` 中保存配置、SQLite 登记和操作日志、私有 Git 仓库以及任务工作区。主工程继续使用原来的 `.svn`。任务中的 Git 提交和检查点都在本机，工具没有远程提交命令。

每个项目的管理操作使用文件锁串行化，各任务内的开发和测试可并行进行。合并开始前会记录预期的文件内容、SVN 状态和执行步骤。中断后运行 `svn-wt doctor` 和 `svn-wt recover`。恢复会检查步骤的前后状态，接续未完成操作。遇到中断期间的人工修改时保留现场并报告路径。合并写入和恢复期间，请等待命令结束后再用其他编辑器或原生 SVN 修改涉及的路径。工具的项目锁只协调 `svn-wt` 进程。

结构变更的预演会在管理目录下临时复制当前工作副本的 SVN 元数据，并仅还原涉及的工作文件。支持写时复制的文件系统会利用该能力，其他文件系统需要为这次临时复制预留空间。普通文本内容合并直接使用本地 Git 对象。

## 运行验证

```sh
make test
```

回归测试由 Go 编写，需要 `svnadmin` 和 `svnlook`。测试在临时目录创建真实 SVN 仓库和 Git Worktree，覆盖并行创建、共享规范传播、多次合回、人工修改、SVN 更新、冲突解决、撤回、中断恢复和最终原生 SVN 提交。`tests/testdata` 保存旧版生成的 SQLite 记录和 Git 对象，用于验证历史任务和中断日志的兼容性。

在具有 systemd 用户服务和 cgroup v2 的 Linux/WSL2 上，执行 `make bench` 对当前 Go 二进制运行大样本基准，临时仓库位于 tmpfs。执行 `make bench-ext4` 可在 ext4 上测试 103 个文件，其中最大的为 4 MiB，要求 `/tmp` 位于 ext4。每轮测试将整个进程组限制到单核的 60%、768 MiB 内存、零交换。运行结束时打印本次结果目录，位于 `benchmarks/runs/`，其中的 CSV 和 JSON 分别记录各指令耗时、CPU、峰值 RSS 和测试环境。迁移前的对比见[历史性能报告](benchmarks/RESULTS.md)。
