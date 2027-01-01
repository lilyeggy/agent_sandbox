# 真实 agentfs（M4）接入沙箱联调报告

日期：2026-12-30  
沙箱分支：`feat/agentfs-m4-integration`（基于 `main` `ee62e63`）  
agentfs 版本：M4 代码树（M4 提交 `5acfeb5` 之后的文档提交 HEAD `25696ead72e5ad8cbf3e52e9115f5c5f36a9b7ca`，本地只读使用，未改动 agentfs 仓库）

> 本文所有主机、用户名、路径均使用占位符：`<kvm-host>` 为 KVM 服务器，`<user>` 为普通用户，`<iso-tmp>` 为本次用 `mktemp -d /tmp/sbx-test.XXXXXX` 创建的隔离目录，`<fuse-root>` 为 `<iso-tmp>/fuse`。本文取代 `OVERNIGHT_REPORT.md` §7.1 中“FS 仅到 M0、服务器没有可用真实 FS 服务”的旧结论。

## 1. 结论摘要

- **真实 `agentfsd`（HTTP API v0 + 非 root Linux FUSE）替换 `fsstub` 后，沙箱侧 `internal/fsclient` 与 FS `Store` 无需任何代码改动**：路由、字段、ETag、错误码全部对齐 agentfs M4。
- **服务器 KVM 真机测试全绿**：本地目录模式与 FS 模式（真实 `agentfsd`）下，`TestRealVM*`（除本地模式主动 skip 的 FS 专属只读用例外）与 `TestDeterministicAgentRealVM` 全部 PASS；FS 模式下连新增的只读状态负向测试在内 7 个 `TestRealVM*` 全部 PASS。
- **真实 `sandboxd` 二进制 E2E 全过（20/20）**：分别验证了本地模式实例与传 `-fs-url`、`-mount-root` 的 FS 模式实例（开启 `cpu.small=3,cpu.large=1` 预热池，含热视图命中）。
- **负向验收通过**：
  - guest 挂载面写 `/workspace/.agent/state.json` 失败，shell 报 `Read-only file system`（EROFS，退出码非 0）；在 `.agent` 下 `touch` 新文件同样 EROFS；
  - 失败后 API 读取 state 内容与原 ETag 均不变；
  - 通过 API `PUT/PATCH /state` 写状态后，guest 内 `cat /workspace/.agent/state.json` 立即读到新内容（同一台已挂载 VM 内也成立）；
  - 普通 HTTP `/file` 写 `.agent/state.json` 返回 `403 readonly_prefix`，而过期 `If-Match` 写 `/state` 返回 `409 state_conflict` 且顶层 `current_etag` 正确。
- **agentfs 自带 `TestFuseIntegration` 在裸机 KVM 宿主机也通过（8/8 子测试）**，前提是显式 `umask 022`（该测试硬编码断言 `0644`/`0755`；服务器非登录 shell 默认 umask 为 `0002`，不设 `umask 022` 时仅这两个权限位断言会因 `0664`/`0775` 失败，数据读写与只读断言本身不受影响——首轮未设 `umask 022` 时沙箱侧所有 KVM 测试同样全过）。
- **未触碰原有运行目录**：`~/agent-sandbox` 的 `bin/`、`images/`、`vendor/`、`run/`、`workspaces/` 全程未写入；所有源码副本、二进制、SQLite DB、FUSE 挂载点、`GOCACHE`/`GOMODCACHE` 均在 `<iso-tmp>` 内，`trap` 退出时清理（含先 `chmod -R u+w` 再删只读 Go 模块缓存）。跑完后独立只读复核：`/tmp/sbx-test.*` 残留为 0、`agentfs` FUSE 挂载残留为 0、相关进程残留为 0、187xx 监听端口残留为 0。

## 2. 只读前置核查结果（任务 1）

### 2.1 服务器 FUSE / 权限核查

| 检查项 | 实测结果 | 结论 |
|---|---|---|
| `/dev/fuse` | `crw-rw-rw- 1 root root 10,229` | 普通用户可读写，可开 FUSE |
| `fusermount` / `fusermount3` | 均存在于 `/usr/bin`；`fusermount` 是指向 `fusermount3` 的符号链接 | 可用 |
| `fusermount3` 权限位 | `-rwsr-xr-x`（setuid root），版本 `3.10.5` | 非 root 可通过它挂载/卸载 |
| `/etc/fuse.conf` | 含未注释的独立一行 `user_allow_other` | agentfs FUSE 硬编码 `AllowOther: true` 的前提已满足 |
| `/proc/filesystems` | 含 `nodev fuse` | FUSE 内核支持就绪 |
| KVM 与用户组 | `/dev/kvm` 存在且当前用户在 `kvm` 组；无免密 sudo | 全程非 root 运行，无需 sudo |
| 187xx 端口段 | 测试前无 187xx 监听、无残留用户态 `sandboxd`/`agentfsd`/`virtiofsd`/`cloud-hypervisor` | 端口可安全动态选取 |

`agentfsd` 启动后 FUSE 挂载在 `/proc/self/mountinfo` 中的真实条目（脱敏）：

```text
... rw,nosuid,nodev,relatime ... - fuse.agentfs agentfs rw,user_id=<uid>,group_id=<gid>,allow_other,max_read=131072
```

### 2.2 从 agentfs 源码核实的启动参数与行为（非猜测）

源码位置均在 agentfs 仓库内（下文以 `agentfs/` 代指其根目录）：

| 参数 | 默认值 | 说明与本次用法 |
|---|---|---|
| `--addr` | `:8790` | HTTP 监听地址。本次显式传 `--addr 127.0.0.1:<port>`（默认绑全网卡且 HTTP 无鉴权，联调只绑回环）。注意 **agentfsd 的参数是 `--addr`，不是 `--listen`**；`-mount-root` 是 sandboxd 的参数，不是 agentfsd 的 |
| `--db` | `agentfs.db` | SQLite 数据库文件路径（纯 Go `modernc.org/sqlite`，WAL 模式，伴随 `-wal`/`-shm` 文件）。**父目录必须预先 `mkdir -p`**，`storage.Open` 不会创建父目录。本次传 `<iso-tmp>/db/agentfs.db` |
| `--fuse-root` | `/run/agentfs` | 全局唯一 FUSE 挂载点；传 `--fuse-root=""` 才禁用 FUSE。默认 `/run/agentfs` 普通用户无权创建，所以本次传 `--fuse-root <iso-tmp>/fuse` |
| `--fuse-debug` | `false` | go-fuse debug 日志开关，本次未开 |

其他关键行为：

- **不读业务环境变量**：`cmd/agentfsd/main.go` 没有 `os.Getenv`；监听地址等只能走 flag。
- **FUSE 挂载失败只告警不退出**：`main.go:41-48` 在 `fsfuse.Mount` 出错时仅打 `agentfsd: FUSE disabled (...)` 然后继续跑 HTTP。因此联调脚本**不能只看 HTTP `/healthz`**，必须同时断言：
  1. 日志含 `agentfsd: FUSE mounted at <fuse-root>`；
  2. `mountpoint -q <fuse-root>` 成功；
  3. `/proc/self/mountinfo` 存在该 `fuse.agentfs` 挂载。
- **目录布局**：全局只有一个 FUSE 挂载，工作区是挂载点下的顶层目录 `<fuse-root>/<wsID>`（`pkg/fsfuse/fuse_linux.go`），不是每个工作区单独 mount。`wsID` 需匹配 `^[a-zA-Z0-9._-]+$`。沙箱测试生成的 `w1-<unixnano>`、`agent-det-vm-<unixnano>` 均合法。
- **构建纯 Go、无需 libfuse 头文件**：`go-fuse/v2` 直接走 syscall 操作 `/dev/fuse`，`modernc.org/sqlite` 纯 Go；服务器上用 `vendor/go/bin/go`（Go 1.27.5，`GOTOOLCHAIN=local`）即可 `go build ./cmd/agentfsd`。
- **退出与卸载**：向 `agentfsd` 发 `SIGTERM`/`SIGINT` → HTTP `Shutdown`（5s 超时）→ `fuseSrv.Unmount()`（内部调 `fusermount3 -u`）→ 关闭存储。正确停机顺序是**先停 `sandboxd`/detach 并销毁所有 VM 与 virtiofsd，再停 `agentfsd`**，否则 virtiofsd 仍持有 FUSE 内文件句柄时可能让卸载遇到 `EBUSY`（agentfsd 即使卸载报错也会退出，所以要确保卸载成功、无残留挂载后再删目录）。
- **与沙箱契约对齐点**（`internal/fsclient/client.go` 对照 agentfs `pkg/httpapi`）：
  - `GET /healthz`、工作区 CRUD/clone、`/read`、`PUT /file`、`/list`、`/tree`、`/delete`、`/move`、`GET/PUT/PATCH /state` 路径与字段一致；
  - 不存在 state 时 agentfs 返回 `200` + `{}` 且**不带 ETag** 头，`fsclient` + `getFSState` 将其映射为 `Exists=false`（`state.go` 注释中的预期分支）；
  - ETag 为不带引号的 sha256 hex，通过 `ETag` 响应头或 JSON `etag` 字段返回；
  - CAS 冲突返回 `409 state_conflict` 并带顶层 `current_etag` 和 `ETag` 头，`parseError` 能正确提取。

## 3. 原理说明：为什么两层文件系统套在一起能通（图解）

### 3.1 一句话比喻

把 **Workspace** 想成仓库的一本“台账 + 货物仓库”，而计算（VM）是按需租用的“临时工位”：

- **agentfs** 是“保管员”：它不直接把文件摊在宿主机某个普通目录里，而是把文件内容和目录结构以对象/COW 树的形式记在 **SQLite** 里，树本身缓存在 `agentfsd` 进程内存中。它同时开两扇窗办业务：
  - **HTTP 窗口**（给控制面 / API 用）；
  - **FUSE 窗口**（一个伪装成本地目录的“柜台”，让宿主机进程以为在读写普通文件夹）。
- **virtiofsd** 是“传话筒 / 跑腿员”：guest 里的进程以为自己在操作 `/workspace` 目录，实际上每个 `open/read/write/stat` 都被 guest 内核查包后，通过 virtio-fs 队列发给 virtiofsd；virtiofsd 再替它在宿主机目录（这里就是 `<fuse-root>/<wsID>`，也就是 FUSE 窗口）执行同样的系统调用。
- **Cloud Hypervisor** 是“工位与传话管道之间的接线员”：负责在 attach 时把 virtiofsd 用 `vm.add-fs` 热插进已经开机的 VM，并在 guest 里执行 `mount -t virtiofs workspace /workspace`。

所以 virtiofsd 根本不关心 `<fuse-root>/<wsID>` 背后是 ext4、tmpfs 还是 agentfs 的 FUSE——它只对宿主机路径做 POSIX 调用；而 agentfs 在 FUSE 那头接住这些调用，翻译成对自己 COW 树的读写。

### 3.2 两条访问面的完整链路图

```text
┌──────────────────────────── 宿主机（<user>，非 root） ───────────────────────────┐
│                                                                                  │
│  API 面（给控制面 / Agent）                                                       │
│  sandboxd ──HTTP──> fsclient ──HTTP──> ┌───────────────────────────────────────┐ │
│  (FSStore, 绝不碰本地 ws 磁盘)         │ agentfsd                              │ │
│                                        │  HTTP API v0 ─┐                       │ │
│  挂载面（给 microVM）                   │               ├─> core.Manager        │ │
│  virtiofsd ──open/pwrite/readdir──>     │  FUSE (/dev/fuse)                     │ │
│     │  访问 <fuse-root>/<wsID>  ▲       │  go-fuse 节点层   │   │  读写           │ │
│     │                           │       └──────────────────┼───┼─────────────────┘ │
│     │                           └──────── 同一进程内存 COW 树 ▼   ▼                 │
│     │                                        提交对象 + 分支 head 到 SQLite (WAL)   │
└─────┼────────────────────────────────────────────────────────────────────────────┘
      │ vhost-user socket（fs.sock）          ▲ 内核 FUSE 通道 /dev/fuse
      ▼                                        │
┌──────────────────────┐                ┌────────┴──────────┐
│ Cloud Hypervisor VMM │                │ 宿主机内核 FUSE   │
│ (vm.add-fs 热插拔)   │                │ 驱动              │
└──────────┬───────────┘                └───────────────────┘
           │ virtio-fs virtqueue（共享内存队列，--memory shared=on）
           ▼
┌─────────────────────────────────────────────────────────────────┐
│ guest microVM：内核 virtio-fs 驱动挂载 /workspace（tag=workspace） │
│   /bin/sh: cat /workspace/.agent/state.json                      │
│   /bin/sh: echo x > /workspace/.agent/state.json  ──> EROFS      │
│   （exec 控制通道另走 vsock guest agent，不走 virtiofs 数据面）   │
└─────────────────────────────────────────────────────────────────┘
```

注意区分两条通道：
- **vsock + guest agent**：只负责控制面 `ping` / `exec`（把命令送进 VM 拿 stdout/stderr/exit code）；
- **virtiofs（virtqueue + vhost-user）**：负责 `/workspace` 文件数据与元数据。

### 3.3 为什么 `.agent` 在挂载面只读、API `/state` 却能写，而且马上读得到？

工作区创建时沙箱固定传 `readonly_prefixes:["/.agent"]`（`internal/workspace/workspace.go:182`）。agentfs 中这个前缀是“写保护名单”，**只拦截普通文件写路径，专门给 `/state` 接口留了正门**：

| 操作 | 路径 | 结果 | 原因 |
|---|---|---|---|
| guest `cat /workspace/.agent/state.json` | virtiofs → virtiofsd → FUSE Read | 200 / 正常读 | 只读前缀允许读 |
| guest `echo ... > /workspace/.agent/state.json` | FUSE Open(O_WRONLY)/Setattr | **EROFS**（`Read-only file system`） | core 返回 `readonly_prefix`，FUSE `errnoOf` 映射为 `syscall.EROFS`，经 virtiofsd 原样带回 guest |
| guest `touch /workspace/.agent/x` / `mkdir` / `chmod` / `rm` | FUSE Create/Mkdir/Setattr/Unlink | **EROFS** | 同上，覆盖 `.agent` 下所有写操作 |
| HTTP `PUT /workspaces/{id}/files?path=.agent/...` | fsclient `PutFile` → agentfs `/file` | **403 `readonly_prefix`** | 通用文件 API 也受只读前缀保护 |
| HTTP `PUT/PATCH /workspaces/{id}/state` | fsclient `PutState/PatchState` → agentfs `/state` | **200 成功，ETag 更新** | `/state` 是核心层专门入口，绕过 `readonly_prefixes`，并支持 `If-Match` / `If-None-Match` CAS |

**跨面“刚写完就读到”为什么不会读到旧缓存**——这里有三层缓存被同时关掉了：

1. **agentfs FUSE 层**：`EntryTimeout = AttrTimeout = NegativeTimeout = 0`，且 `Open` 返回 `FOPEN_DIRECT_IO` → 宿主机内核 FUSE 不缓存目录项、属性和文件页缓存，每次读写直达 `agentfsd` 内存里的最新 COW 树；
2. **virtiofsd 层**：沙箱启动 virtiofsd 时带 `--cache=never`（`internal/runtime/cloudhypervisor.go:537`）→ virtiofsd 不要求 guest 保留文件页缓存；
3. **agentfs 写提交粒度**：HTTP `/state` 是同步事务提交（提交后才返回 200），所以返回成功那一刻树已更新。反之，guest 经 FUSE 写普通文件时，数据先缓冲在 FUSE file handle 里，**到 `Flush`/`Fsync`/`Release`（如 shell 关闭重定向文件句柄）才真正提交成新 tree/commit**——所以 guest 写完后、关闭句柄后 API 读回就能看见。

## 4. 代码改动

仅新增 1 个真机集成测试文件内用例，生产代码零改动：

- `internal/compute/real_vm_test.go:318`：新增 `TestRealVMFSAgentStateReadonly`
  - 仅当 `SANDBOXD_TEST_VM=1`（外层 `newRealVMManager` 控制）且设置了 `SANDBOXD_TEST_FS_URL` 时运行；本地模式或未开 VM 测试时 `t.Skip`，不影响原有本地回归。
  - 步骤：API `PutState(IfNoneMatch="*")` 初始化 → 断言通用 `store.Write` 写 `.agent/state.json` 返回 `403 readonly_prefix` → `mgr.Attach` 起真实 microVM → guest 读 state → guest 覆写 `.agent/state.json` 断言退出码非 0 且 stderr 含 `Read-only file system` → API 读回确认内容未变 → 带最新 ETag `PatchState` → guest 在同一挂载上再次 `cat` 读到新值。测试结束自动 `Detach` 并删除 FS Workspace。
  - 测试名以 `TestRealVM` 开头，因此原有 `-run '^TestRealVM'` 命令无需改变即可在 FS 模式下自动覆盖。

## 4.1 按分支挂载 AgentFS（virtiofs 直通分支 FUSE 目录）

`agentfsd` 带 `--fuse-root <mainFuseRoot> --fuse-branch-root <branchFuseRoot>` 启动时，`sandboxd` 增加 `-branch-mount-root <branchFuseRoot>`（环境变量 `SANDBOXD_BRANCH_MOUNT_ROOT`），需与 `-fs-url`、`-mount-root` 同时配置。

- `POST /computes`、`POST /exec` 新增可选 `"branch"` 字段；`""` 与 `"main"` 归一化为 `main`，挂载源保持 `<mount-root>/<wsID>`；非 `main` 分支挂载源为 `<branch-mount-root>/<wsID>/<url.PathEscape(branch)>`，如 `feature/login` → `feature%2Flogin`。`ComputeInfo.Branch` 与 `ExecResponse.Branch` 返回归一化分支名。
- 非 `main` 分支通过 `GET /v1/workspaces/{id}/branches` 仅校验元数据（不读文件内容）；分支必须先由 Agent 直接调 AgentFS HTTP 创建，否则返回 HTTP 404 `branch_not_found`。未配置分支挂载根或本地模式请求非 `main` 分支返回 HTTP 400 `branch_mount_not_configured`。`sandboxd` 原有 `/workspaces/{id}/files`、`/state` 等 HTTP 文件接口及 `fsclient` 读写方法均不变，Agent 直接读写分支文件/建删分支走 AgentFS HTTP（`?branch=`）。
- 热视图缓存 key 变为 `(spec, workspaceID, branch)`，删除工作区时仍按 `workspaceID` 驱逐该工作区所有分支的热视图。
- 文件数据通路：`VM → virtiofs → virtiofsd → 宿主机分支 FUSE → agentfsd`，文件字节不经过 `sandboxd` 进程内存。分支根目录本身不允许 `chmod`/`rename`/`unlink`/`rmdir`/`setattr`（EPERM），分支内部文件/子目录读写、创建、`mkdir`、`mv`、执行正常。
- 分支挂载面 `.agent` 只读取决于工作区创建时的 `readonly_prefixes` 是否包含 `/.agent`：`sandboxd` 的 `POST /workspaces`（`workspace.Store.Create`，FS 模式）会自动传 `readonly_prefixes: ["/.agent"]`；绕过 `sandboxd` 直接调 `agentfsd` `POST /v1/workspaces` 的调用方必须自行传 `"readonly_prefixes":["/.agent"]`，否则 `.agent` 不返回 `EROFS`。配置后 guest 写 `/workspace/.agent/...` 返回 `EROFS`（`Read-only file system`），API `/state` 写入对 guest 实时可见。
- guest 用普通 `>` 覆盖写入更短内容依赖 `agentfsd` 包含 FUSE Setattr handle truncate 修复（分支 `fix/fuse-setattr-truncate`）；旧版 `agentfsd` 覆盖成更短内容时可能残留旧尾部字节。

## 5. 验证结果（明确区分环境）

### 5.1 本地验证：Windows 上的 WSL2（Go 1.27.5，无 `/dev/kvm`，非 microVM）

在 WSL 内 `mktemp -d` 隔离副本中编译运行（`GOCACHE`/`GOPATH` 均指向临时目录，退出自动删除）：

| 命令 | 结果 |
|---|---|
| `go vet ./...` | PASS，无输出 |
| `go test ./...`（未设 `SANDBOXD_TEST_VM`） | 全部 PASS：`cmd/fsstub`、`internal/agent`、`internal/compute`、`internal/fsclient`、`internal/httpapi`、`internal/pool`、`internal/runtime`、`internal/workspace` 均 `ok`；新增测试在此 skip |

### 5.2 服务器裸机 KVM 验证（真实 Cloud Hypervisor v55 + virtiofsd 1.10 + agentfsd M4）

环境：Linux `6.8.0-136-generic`，Go `1.27.5 linux/amd64`，`fusermount3 3.10.5`，非 root `<user>`。隔离根目录 `<iso-tmp>` 内放置 `bin`、`vendor`、`images` 三个指向原有工具链目录的**只读用途软链接**（测试只读取并执行其中的二进制/内核/rootfs，绝不往这三个软链接里写文件），`run/`、`workspaces` 数据、`out/` 自建二进制、`db/`、`<fuse-root>` 全是 `<iso-tmp>` 下的真实新目录，`SANDBOXD_ROOT=<iso-tmp>`。

agentfsd 启动命令：

```bash
mkdir -p <iso-tmp>/db <iso-tmp>/fuse
<iso-tmp>/out/agentfsd --addr 127.0.0.1:18741 \
  --db <iso-tmp>/db/agentfs.db --fuse-root <iso-tmp>/fuse &
# 等待并断言：curl /healthz 成功 + 日志含 "FUSE mounted at" + mountpoint -q 成功
```

（以上端口为本轮自动探测的空闲端口；脚本还会对 HTTP-only 的假阳性兜底报错退出。）

#### A. agentfs 自带 FUSE 集成测试（裸机首测）

命令：在 `umask 022` 下 `go test ./pkg/fsfuse -run '^TestFuseIntegration$' -v -count=1`  
结果：**PASS（`ok agentfs/pkg/fsfuse 0.126s`）**，8 个子测试全 PASS：

- `dynamic_workspace_dirs`、`shell_write_immediately_visible_over_HTTP`、`chmod_+x_and_execute`、`append_operator`、`readonly_prefix_EROFS_and_state_bypass`、`symlink_containment`、`mkdir_rename_truncate_chmod_utimes`。

备注（环境差异记录）：服务器非登录 shell 默认 `umask 0002`；未显式设 `umask 022` 时该测试仅 `shell_write...` 和 `chmod_+x...` 两条 mode 断言失败（得到 `0664`/`0775`，期望 `0644`/`0755`），其余 6 个子测试（含 EROFS 与双向读写）仍全部 PASS。这是测试对调用方 umask 的假设，不是 agentfs FUSE 功能缺陷。

#### B. 本地目录模式 `TestRealVM*` 与确定性 Agent（真机 KVM）

命令（在沙箱源码隔离副本根目录执行）：

```bash
SANDBOXD_ROOT=<iso-tmp> SANDBOXD_TEST_VM=1 \
SANDBOXD_TEST_FS_URL= SANDBOXD_TEST_MOUNT_ROOT= \
  go test ./internal/compute -run '^TestRealVM' -v -count=1
SANDBOXD_ROOT=<iso-tmp> SANDBOXD_TEST_VM=1 \
SANDBOXD_TEST_FS_URL= SANDBOXD_TEST_MOUNT_ROOT= \
  go test ./internal/agent -run '^TestDeterministicAgentRealVM$' -v -count=1
```

| 测试 | 结果 | 耗时 |
|---|---|---|
| `TestRealVMOneShotVirtiofs` | PASS | 1.41s |
| `TestRealVMMultiWriterAndConcurrentComputes` | PASS | 2.63s |
| `TestRealVMWarmPoolHitAndReplenish` | PASS | 3.33s |
| `TestRealVMHotPoolAttach` | PASS | 2.49s |
| `TestRealVMBurstOverPoolFallsBackToCold` | PASS | 2.76s |
| `TestRealVMGPURejectedAndTimeout` | PASS | 1.49s |
| `TestRealVMFSAgentStateReadonly`（新增） | SKIP（预期：本地模式没有外部 FS `readonly_prefixes` 语义） | 0.00s |
| compute 包整体 | `ok agent-sandbox/internal/compute` | 14.129s |
| `TestDeterministicAgentRealVM` | PASS | 5.11s |

#### C. FS 模式 `TestRealVM*` 与确定性 Agent（真实 agentfs，非 fsstub）

环境变量：

```bash
export SANDBOXD_TEST_VM=1
export SANDBOXD_TEST_FS_URL=http://127.0.0.1:18741
export SANDBOXD_TEST_MOUNT_ROOT=<fuse-root>   # 即 <iso-tmp>/fuse
go test ./internal/compute -run '^TestRealVM' -v -count=1
go test ./internal/agent -run '^TestDeterministicAgentRealVM$' -v -count=1
```

| 测试 | 结果 | 耗时 |
|---|---|---|
| `TestRealVMOneShotVirtiofs` | PASS（virtiofsd 共享 `<fuse-root>/<wsID>`，guest 内 `/proc/mounts` 为 virtiofs，写 `progress.txt` 后 API 读回一致） | 1.06s |
| `TestRealVMMultiWriterAndConcurrentComputes` | PASS（API 与两台不同规格 VM 交叉读写、并发挂载） | 2.13s |
| `TestRealVMWarmPoolHitAndReplenish` | PASS | 2.93s |
| `TestRealVMHotPoolAttach` | PASS（热视图命中 + 后台补充） | 2.28s |
| `TestRealVMBurstOverPoolFallsBackToCold` | PASS（4 并发池 2：2 热命中、2 回退冷启动） | 2.67s |
| `TestRealVMGPURejectedAndTimeout` | PASS | 1.49s |
| **`TestRealVMFSAgentStateReadonly`（新增负向验收）** | **PASS** | **1.44s** |
| compute 包整体 | `ok agent-sandbox/internal/compute` | 14.011s |
| `TestDeterministicAgentRealVM` | PASS（5.40s：含 CAS 冲突重试、guest 写日志与 `calc.sh`、`chmod +x` 执行脚本、`>>` 追加、跨 `cpu.small`/`cpu.large` 读 `.agent/state.json`、零 Compute 最终核对） | 5.40s |

测试结束后的隔离状态检查：

```text
POST_TEST_CHECK run_dir_entries=0 fs_workspaces={"workspaces":[]}
```

即每个用例注册的 Workspace 删除清理在 agentfs（含 `readonly_prefixes:["/.agent"]` 的工作区）上全部成功，没有残留工作区或孤儿 VM run 目录。

#### D. 真实 `sandboxd` 二进制 E2E（`-fs-url` + `-mount-root` + 预热池/热视图）

本轮通过 `-o <iso-tmp>/out/...` 编译 `sandboxd`（未写 `<iso-tmp>/bin` 软链接指向的目录），启动了两个隔离实例：

1. 本地模式实例（端口 18751）：

   ```bash
   sandboxd -runtime cloud-hypervisor -root <iso-tmp> -data-dir <iso-tmp>/data-local \
     -host 127.0.0.1 -port 18751
   ```

2. FS 模式实例（端口 18761）：

   ```bash
   sandboxd -runtime cloud-hypervisor -root <iso-tmp> -data-dir <iso-tmp>/data-fs \
     -host 127.0.0.1 -port 18761 -warm-pool cpu.small=3,cpu.large=1 \
     -fs-url http://127.0.0.1:18741 -mount-root <fuse-root>
   ```

通过真实 HTTP API 逐项断言，20/20 PASS：

| 检查项 | 实测结果 |
|---|---|
| 本地实例：建工作区 / `/exec` 写文件 / API 读回 / 删除 | 全部 PASS（`201` → `exit_code=0`（冷启动 `attach_ms=1194.6`）→ API 读到 `local-ok\n` → `200`） |
| `POST /pool/warm` | PASS：`cpu.small idle=3/3`、`cpu.large idle=1/1` |
| `POST /workspaces`（sandboxd 自动传 `readonly_prefixes:["/.agent"]`） | PASS `201`；宿主机侧 `<fuse-root>/<wsID>` 目录立即可见（FUSE 动态根目录生效） |
| `PUT /state`（`If-None-Match: *`） | PASS `200`，`exists=true`，得到非空 ETag `cab4490a...` |
| guest `cat /workspace/.agent/state.json`（API 写后读） | PASS：stdout `'{"marker":"api-initial","phase":"planning"}'`，`exit=0`，通用预热命中 `warm_hit=True`、`attach_ms=59.33ms` |
| **guest `echo guest-bad > /workspace/.agent/state.json`（负向）** | **PASS：`exit_code=1`，stderr `'/bin/bash: line 1: /workspace/.agent/state.json: Read-only file system'`，本次命中热视图 `attach_ms=0.6ms`** |
| **guest `touch /workspace/.agent/created-by-guest`（负向）** | **PASS：`exit_code=1`，stderr `'touch: /workspace/.agent/created-by-guest: Read-only file system'`** |
| 失败写后 `GET /state` | PASS：ETag 与初始完全一致（`etag_match=True`），`marker` 仍为 `api-initial` |
| API `PATCH /state`（带 `If-Match`） | PASS `200`，新 ETag `359fb311...` ≠ 旧 ETag |
| guest 再次 `cat /workspace/.agent/state.json` | PASS：stdout `'{"marker":"api-patch","phase":"running","step":1}'` |
| guest 普通目录写 `normal.txt` → API 读 | PASS：API 读到 `guest-wrote\n`（热视图命中 `attach_ms=0.47ms`；证明 FUSE handle 关闭提交对 virtiofsd 正常生效） |
| 用过期 `etag1` `PUT /state` | PASS：`409`，`code=state_conflict`，顶层 `current_etag` 等于当前最新 ETag |
| 通用 `PUT /files?path=.agent/state.json` | PASS：`403`，`code=readonly_prefix` |
| 多次一次性 `/exec` 后 `GET /computes` | PASS：`attached` 状态数量为 0 |
| `DELETE /workspaces/{id}` | PASS：返回 `200`，随后 `GET` 为 `404`，宿主机 `<fuse-root>/<wsID>` 也已消失（同时走了 `EvictHotWorkspace`） |
| 清理后再次 `POST /pool/warm` + `GET /pool` | PASS：预热池补充回 `cpu.small idle=3/3`、`cpu.large idle=1/1`，无槽位泄漏 |

## 6. 相比 `fsstub` 多验证了哪些、沙箱改动在哪一层

`fsstub` 只是“HTTP 契约 + 本地普通目录”的桩：它没有 FUSE 挂载、没有 COW/SQLite 树、也没有在挂载面拦截 `.agent`（在 fsstub 下 guest 是可以直接改写 `.agent/state.json` 的）。本次真实 agentfs 联调新覆盖了：

1. **API 写 → SQLite/WAL + 内存 COW 树提交 → FUSE 读取 → virtiofsd → guest** 的双层翻译路径（过去 fsstub 的路径是 ext4/tmpfs 目录 → virtiofsd）；
2. **挂载面 `.agent` 的 EROFS 强制拦截**（`readonly_prefixes` 真正跨越了 HTTP → FUSE → virtiofs → guest 四层边界）；
3. **FUSE 写缓冲在 `Flush`/`Release` 时提交**、与沙箱 `chmod`、追加、`rename`/关闭语义配合，能被 guest 正常执行脚本并被 API 读回；
4. **agentfs FUSE 的 `AllowOther` + 零缓存超时 / `FOPEN_DIRECT_IO` + virtiofsd `--cache=never`** 组合下的跨面立即可见性（含同一台挂载中的 VM 内多次读）；
5. **真实 `sandboxd` 二进制参数链路**（`-fs-url` / `-mount-root`）、预热池、热视图缓存与 `EvictHotWorkspace` 在 agentfs FUSE 后端上的协同。

适配层改动为零：之前预留的 `fsclient` 契约与 agentfs M4 实测完全吻合（包括不存在 state 返回 `200 {}` 无 ETag、ETag 无引号、`current_etag` 顶层字段）。

## 7. 仍未验证的边界与风险（如实声明）

1. **未跑真实 LLM Agent**：`TestRealAgentIntegration`（`SANDBOXD_TEST_REAL_AGENT=1`）需要可用模型凭据/CLI，本次未执行；跑的是确定性脚本 Agent。
2. **同文件并发写与覆盖合并**：现有 `TestRealVMMultiWriter...` 并发写的是不同文件（API 写 `external.txt`、VM 写 `vm.txt`），外加同一 VM 内顺序读写。多个 VM 同时写**同一个**文件时，agentfs FUSE 是每 handle 内存缓冲后 `Flush/Release` 整体提交，粒度与冲突语义不同于本地 tmpfs 页缓存直写，未做并发压测。
3. **冷启动 attach 在 FS 模式的样本量**：FS 模式的 `TestRealVMOneShotVirtiofs` 覆盖了冷启动挂载（PASS），但未跑 `cmd/bench` 做统计级冷/热延迟基准；E2E 里记录的 `59ms`/`0.5ms` 只是单次预热/热视图样本，不能当均值或 p99。
4. **mmap / 直接执行编译型 ELF 二进制**：确定性 Agent 执行的是 `#!/bin/sh` 脚本（由解释器读取），未验证 guest 对 `/workspace` 内编译型 ELF 做 `mmap` 执行（agentfs FUSE 开了 `FOPEN_DIRECT_IO`，virtiofsd 又有 `--cache=never`，`mmap` 路径未实测）。
5. **缓存一致性的压力边界**：只验证了小文件顺序 API 写后 guest 读（以及并发不同文件）；高并发多 VM 同时读写同一目录/同一文件时的属性缓存、目录项一致性和长尾延迟未压测。
6. **agentfs 单进程/单写者拓扑**：agentfs M4 是单 daemon + 单 SQLite DB + 全局 `writeMu` 串行提交、每次提交重写 tree 对象（写放大），不支持两个 `agentfsd` 共用一个 DB。本次只验证了“1 个 `agentfsd` + 测试 manager / 1 个 FS `sandboxd`”顺序交替的场景，未测多个 `sandboxd` 同时连同一个 `agentfsd` 压测或分片键/多租户隔离。
7. **绕过 sandboxd 的外部 FS 变更**：热视图 key 为 `(spec, workspaceID)`，指向 `<fuse-root>/<wsID>`。通过 sandboxd 删除工作区会调 `EvictHotWorkspace`（已测）；但若外部客户端直接对 agentfs HTTP 删除并**同名重建** Workspace、绕过 sandboxd，已缓存热视图是否还指向旧树/产生异常未测试。`Store.List()` 每次打 FS API，本身不受本地缓存影响。
8. **agentfsd 崩溃/重启与在线 microVM**：agentfs 自带存储层崩溃恢复测试，但**未验证 `agentfsd` 进程被杀重启时已挂载 guest 和 virtiofsd 的行为**（FUSE 挂载会随进程退出卸载或失联，guest 挂载点大概率出现 I/O 错误；沙箱控制面无自动重挂逻辑）。也无 host 掉电级持久性验证。
9. **生产部署与 systemd 硬化**：本次用 `/tmp` 下临时 FUSE 挂载点和前台子进程启动，验证了非 root 手动路径；未测 `/run/agentfs`（仍需 root 预建/chown）、systemd service 沙箱指令（如 `ProtectSystem`、`PrivateMounts`、`RestrictNamespaces` 对 `fusermount3` setuid 的影响）。HTTP API 无认证，生产需网络隔离或加鉴权。
10. **大文件与配额/容量**：未测接近 64MiB（HTTP `/file` 上限）、256MiB（FUSE 单 handle 缓冲上限）的文件传输、慢速 guest 消费者或大目录 `tree` 分页/性能；agentfs 目前无 GC，长期运行对象累积未评估。
11. **Windows 原生真机测试**：本机 Windows/WSL 无 `/dev/kvm`，本地验证仅为 WSL 控制面单测与 `go vet`，所有 microVM 结论均来自服务器裸机 KVM。

## 8. 隔离与清理措施（可复现要点）

服务器联调严格按隔离模式执行，核心做法（占位符版）：

```bash
# 服务器上，一条 ssh 会话/脚本内：
T=$(mktemp -d /tmp/sbx-test.XXXXXX)
cleanup() {
  # 先停 sandboxd 进程组（setsid 启动，负 PID 杀整组），等其销毁 VM/virtiofsd
  # 再停 agentfsd（触发其 SIGTERM 优雅 Unmount）
  # 兜底只对 argv[0] 位于 "$T/" 下的本测试进程发信号
  if mountpoint -q "$T/fuse" 2>/dev/null; then fusermount3 -u "$T/fuse" || true; fi
  chmod -R u+w "$T" 2>/dev/null || true   # Go module cache 目录为 0555/文件 0444，必须先加写权限
  rm -rf "$T"
}
trap cleanup EXIT

ln -s "$HOME/agent-sandbox/bin" "$T/bin"
ln -s "$HOME/agent-sandbox/vendor" "$T/vendor"
ln -s "$HOME/agent-sandbox/images" "$T/images"
export SANDBOXD_ROOT="$T" GOCACHE="$T/gocache" GOMODCACHE="$T/gomodcache" TMPDIR="$T/tmp"
# 自建二进制输出到 "$T/out/"，绝不写 "$T/bin/"（软链接会穿透到原目录！）
```

踩坑与经验记录：

- **Go module zip 网络波动**：直连 `proxy.golang.org` 下载 zip 时会 302 到 Google Cloud Storage，第二次运行遇到 `storage.googleapis.com` 连接超时。后续改用本地已下载模块 zip 缓存做种子 + `GOPROXY=https://goproxy.cn,direct`，构建稳定且无需碰服务器 `~/go`。
- **Go module cache 只读属性**：`go mod download` 解压出的目录是 `0555`、文件 `0444`，`rm -rf` 直接删会报大量“权限不够”；`trap` 里先 `chmod -R u+w "$T"` 即可彻底删净。
- **最终环境复核**：最后一轮输出 `CLEANUP_SUMMARY fuse_mounts_left=0 procs_left=0 temp_dir_exists=no`，独立新 ssh 复核亦无 `/tmp/sbx-test.*` 残留、无 agentfs 挂载残留、无相关进程与 187xx 端口监听；原 `~/agent-sandbox/run` 为空、`workspaces` 仍只有原先的 `demo`，`bin/` 文件时间戳未变。
