# svn-worktree

`svn-wt` 让多个需求在独立的本地 Git Worktree 中开发，共用一个 SVN 主工作副本。每个任务从主工程当前的文件状态开始，可以经历多轮开发、测试和返工。由你决定何时合回本地，以及何时使用原生 SVN 提交。

## 安装与依赖

在 x86-64 Linux 或 WSL2 上运行编译好的 `svn-wt`，需要 Git、SVN 客户端和 GNU Coreutils（提供合并预演用的 `cp`）。SQLite 已静态编入二进制。在 Ubuntu（含 WSL2 中的 Ubuntu）上安装运行依赖：

```sh
sudo apt update
sudo apt install git subversion coreutils
```

如果要让任务共用 `server/csv` 等只读 SVN external，还需要 Linux 5.6 或更高版本、当前用户可读写的 `/dev/fuse`，以及 `fusermount3`。Ubuntu 安装命令为 `sudo apt install fuse3`。

**从源码构建**需要 Go 1.23 或更高版本、Make、C 编译器和静态 libc。Ubuntu 的 `build-essential` 包提供后三项。先用 `go version` 确认工具链版本，如需安装或升级 Go，可参见 [Go 官方安装指南](https://go.dev/doc/install)。

```sh
# 在本工具的源码根目录执行，生成 ./svn-wt
sudo apt install build-essential
make build
```

要在任意工作副本中调用命令，可在二进制所在目录执行以下命令。软链接只需创建一次，之后在原位置重新构建即可。

```sh
mkdir -p "$HOME/.local/bin"
ln -s "$(pwd -P)/svn-wt" "$HOME/.local/bin/svn-wt"
export PATH="$HOME/.local/bin:$PATH"
svn-wt --help
```

若新终端中找不到 `svn-wt`，将上面的 `export PATH` 行加入 `~/.zshrc` 或 `~/.bashrc`。已有 Python 版工作区沿用原来的配置、私有 Git 仓库和 SQLite 数据。

## 开始使用

在已有的 SVN 工作副本中执行以下命令，也可以用 `--project /path/to/wc` 指定主工程。

```sh
svn-wt init
svn-wt add login --dry-run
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

`include` 和 `shared` 接受项目相对目录或文件，取两者的并集。`exclude` 支持路径及通配符，匹配目录时排除其子树。版本管理目录、嵌套工作副本和 SVN externals 位于快照边界之外。指定的目录 external 可单独挂载为只读视图。指向工作区外部的普通任务符号链接会报告具体路径，可按项目需要调整范围。

首次导入前可运行 `svn-wt add TASK --dry-run`，查看按当前配置选中的文件路径、逐文件字节数、总数、总大小及风险提示。预览只读取文件元数据，不创建任务或写入 Git 对象。普通 `add` 在导入前向标准错误输出统计和风险路径，并继续创建任务；`--json` 的标准输出仍可供脚本解析。预览和实际创建之间的文件变化以创建时为准。

风险提示会标记常见凭据文件、至少 50 MiB 的文件及常见构建目录中的文件。可用 TOML 数组 `sensitive_patterns` 替换默认敏感路径规则，例如 `sensitive_patterns = [".env", ".env.*", ".ssh", "*.pem", "config/private.toml"]`。通配符按项目相对路径或单个路径分量匹配，只检查名字。要阻止某个文件进入私有 Git 仓库，请在首次创建任务前配置 `exclude`。后续配置只影响新任务，已导入的历史对象会保留。

任务创建时获取主工程当时的共享文件。此后，后台 Watcher 大约每两秒检测一次主工程，并按任务登记待更新路径。`svn-wt status A --json` 的 `shared_pending` 显示最近检测到的差异；`svn-wt resume A` 会立即检查并报告。两种操作都保留任务文件现状。Agent 可以在任务中编辑共享规范，合回之前这些修改只在本任务可见。

需要采用新版规范时，可让负责 A 的 Agent 暂停自己和其他编辑器对任务共享路径的写入，执行 `svn-wt shared sync A`，等命令结束后继续开发。命令会重新读取当前主工程，更新干净文件，并用 `updated`、`local_edits` 分别报告更新和跳过的路径。本地已有修改、已暂存或已在检查点中修改的同名文件会保留；跳过的路径仍可在 `shared_pending` 中看到。同步成功的内容不会计入需求增量。省略任务名会同步所有活动任务，只在这些任务都暂停写入时使用。项目锁只协调 svn-wt 进程。

`shared watch [TASK]` 在前台检测并输出待更新路径。按 Ctrl+C 退出，运行 `svn-wt init` 恢复全项目后台检测。手动同步中断时，`recover` 会核对已经落盘的文件，其余路径可在暂停写入后再次执行 `shared sync TASK` 应用。

**从自动覆盖共享文件的旧版升级**：暂停任务写入并结束旧版的前后台 Watcher，再用新版执行 `svn-wt init`。替换磁盘上的二进制后，已经运行的旧进程仍执行旧逻辑；重启系统也可以结束这些旧进程。已有工作区、检查点和历史记录可以继续使用。

### 多个任务共用主工程的只读 external

在 `svn-wt config` 显示的 TOML 中填写已检出的 **目录 external**，路径相对于主工作副本。支持多个目录，默认列表为空。配置随新任务创建时保存。

```toml
readonly_externals = ["server/csv"]
```

每个任务在相同的相对路径获得一个 Linux FUSE 只读挂载，所有任务直接读取主工程的同一份数据。启用此功能需要 Linux 5.6+、可用的 `/dev/fuse` 和 `fusermount3`。普通用户即可使用。通过任务路径写入、新建、改名、删除或更改权限时，内核会拒绝操作。视图显示主工程当前落盘的普通文件和目录（含本地改动及忽略文件），隐藏 `.svn`、`.git`、符号链接和特殊文件。

```sh
# 在主工程配置好 readonly_externals 后
svn-wt add A
svn-wt add B
svn up
svn-wt status A --json
svn-wt status B --json
```

主工程的 `svn up` 成功结束后，任务再次打开文件或列目录即可看到新增、修改和删除；更新进行中可能看到中间状态。`status` 输出总标记 `externals_ready`，以及每个目录的来源、只读状态、就绪标记和本地修订号（混合修订显示范围）。视图不可用或检测到 SVN 工作副本锁、冲突等异常时，状态查询返回非零退出码，给出对应目录的原因。测试脚本可以用 `svn-wt status A --json && ./run-tests` 串接任务内的测试。

只读目录自动排除在任务的变更、检查点、合回和撤回之外。重启系统、挂载进程退出或源目录被整体替换后，可执行 `svn-wt resume A` 重新连接单个任务，或用 `svn-wt recover` 恢复活动任务。任务归档后仍可读取现有视图，`remove` 会卸载该任务的挂载。遇到占用目标位置的本地文件，工具保留现场并报告路径。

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

### 取消从未合并的任务

先暂停任务写入，执行 `svn-wt discard A --dry-run`，核对工作目录、保留的版本、检查点数量和待合入路径。确认后执行 `svn-wt discard A --preview <preview_id>`。支持刚创建的任务，也支持已有检查点的任务。工具保留任务登记、基线、任务分支和检查点，可用预览中的 `retained_tip` 在私有 Git 仓库中查看当时的提交。

未记录的修改、暂存内容、未跟踪文件以及 Git 忽略文件均会阻止清理。清理复用退役流程的 Git 索引隔离、逐文件核验与中断恢复。被中断时运行 `svn-wt doctor` 查看状态，处理报告的路径后运行 `svn-wt recover`。有合并记录的任务不能使用 `discard`；已验收任务使用 `archive` 和 `remove`。

### 由接替任务退役旧副本

A 已保存检查点，B 接手后合回本地主工程时，可以用 `retire` 回收 A 的工作目录。使用 A 最后一次 `checkpoint` 返回的完整对象 ID，以及 B 的 `merge` 返回的批次号。B 已归档或已回收时也可以操作。

```sh
svn-wt retire A --by B --checkpoint "$a_checkpoint" --merge-id "$b_merge_id" --dry-run --json
```

预览从 A 上次合入的状态（首次合入前用创建时的基线）列出待交接改动。JSON 的 `retirement` 对象包含以下字段。

- `covered` 列出 B 的指定批次直接证明的改动。每项包含路径、类型、A 的 `before` 和 `after`，有批次记录时还提供 `batch.before` 和 `batch.after`。节点值包含类型或模式及 Git 对象 ID，空目录用 `["dir",""]` 表示，缺失用 `null` 表示。SVN 属性按键列出，属性值为 Base64。
- `needs_review` 列出待人工核对的差异。常见原因有 `different_result`（重写或属性值不同）、`deleted_in_batch`（B 删除了 A 要保留的路径）、`not_in_batch`（该批次未记录该路径）、`not_changed_in_batch`（该批次未改变这项内容）和 `different_change`（实际变化与 A 的变化不同）。
- `preview_id` 将两项任务、检查点、合并批次和具体差异绑定到此次预览。例如 B 在批次 12 合入 A 的文件，随后批次 13 只改了别处。此时要用 13 重新预览。只在 12 合入的文件会列入 `needs_review`。同一文件的修改分属两个批次时，按文件比较 A 和指定批次的起点与终点，两端都吻合才自动覆盖。SVN 属性逐键比较，并核对属性所属节点。

```sh
# 从预览 JSON 取 retirement.preview_id。needs_review 为空时直接执行
svn-wt retire A --by B --checkpoint "$a_checkpoint" --merge-id "$b_merge_id" --preview "$preview_id" --json

# needs_review 有条目时，逐项核对后显式接受这一份清单
svn-wt retire A --by B --checkpoint "$a_checkpoint" --merge-id "$b_merge_id" --preview "$preview_id" --accept-review --json
svn-wt status A --json
```

执行时会复核 A 的检查点及合并基线，以及 B 当前检查点对应的最近一次有效合并。过期凭据或已撤回的批次会报错。A 有本机未跟踪文件时，命令以非零状态退出，在 `paths` 中列出路径并保留工作目录。请先核对备份，将文件移出工作目录后重试。检查会遍历实际目录，包括被忽略或排除的文件和嵌套的版本管理目录。未保存修改、暂存内容、Git 工作区锁及异常挂载也会阻止回收。

成功后 A 的状态为 `removed`，`status A --json` 保留 `retirement` 凭据、覆盖清单和人工确认结果。A 的检查点、原合并记录和主 SVN 工作副本保持原样。重复执行相同凭据会返回已完成记录。遇到中断时，执行 `doctor --json` 查看未完成的退役，再用 `recover --json` 接续。开始清理后，工具隔离该任务的 Git 登记并锁定索引，逐个核验和回收文件。此时任务目录可能已部分清理。普通文件在最后核验和删除时使用 Linux 读租约；如有进程仍以写方式打开文件，关闭写入方后可重试。遇到新增文件或权限问题，按报告路径核对备份或恢复目录写权限，再运行 `recover`。

## 状态、存储和恢复

`svn-wt list` 查看任务，`status TASK` 区分未记录和待合入的变更，`diff TASK` 查看相对上次合入状态的工作差异。命令支持 `--json`，错误以非零退出码返回。

在主工程同级的 `.svn-worktrees/<工程名>-<路径标识>/` 中保存配置、SQLite 登记和操作日志、私有 Git 仓库以及任务工作区。主工程继续使用原来的 `.svn`。任务中的 Git 提交和检查点都在本机，工具没有远程提交命令。

每个项目的管理操作使用文件锁串行化，各任务内的开发和测试可并行进行。合并开始前会记录预期的文件内容、SVN 状态和执行步骤。中断后运行 `svn-wt doctor` 和 `svn-wt recover`。恢复会检查步骤的前后状态，接续未完成操作。遇到中断期间的人工修改时保留现场并报告路径。合并写入和恢复期间，请等待命令结束后再用其他编辑器或原生 SVN 修改涉及的路径。工具的项目锁只协调 `svn-wt` 进程。

结构变更的预演会在管理目录下临时复制当前工作副本的 SVN 元数据，并仅还原涉及的工作文件。支持写时复制的文件系统会利用该能力，其他文件系统需要为这次临时复制预留空间。普通文本内容合并直接使用本地 Git 对象。

## 运行验证

```sh
make test
```

回归测试由 Go 编写，需要上述构建环境，以及 Ubuntu 的 `subversion` 包随附的 `svnadmin` 和 `svnlook`。缺少 `fusermount3` 或无法读写 `/dev/fuse` 时，只读 external 的挂载测试会跳过。测试在临时目录创建真实 SVN 仓库和 Git Worktree，覆盖并行创建、共享规范传播、多次合回、人工修改、SVN 更新、冲突解决、撤回、中断恢复和最终原生 SVN 提交。`tests/testdata` 保存旧版生成的 SQLite 记录和 Git 对象，用于验证历史任务和中断日志的兼容性。

性能测试额外使用 `systemd-run --user`，需要可用的 systemd 用户服务和 cgroup v2。`make bench` 在 `/dev/shm` 的 tmpfs 上对当前 Go 二进制运行大样本基准。`make bench-ext4` 还使用 `util-linux` 包中的 `findmnt` 和 `ionice`，要求 `/tmp` 位于 ext4，样本含 103 个文件，其中最大的为 4 MiB。每轮测试将整个进程组限制到单核的 60%、768 MiB 内存、零交换。运行结束时打印本次结果目录，位于 `benchmarks/runs/`，其中的 CSV 和 JSON 分别记录各指令耗时、CPU、峰值 RSS 和测试环境。迁移前的对比见[历史性能报告](benchmarks/RESULTS.md)。
