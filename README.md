# sandboxd — 存算分离 Agent Sandbox 原型（v1：真实 microVM）

一个**按需附着的 Compute** 最小实现：Compute 是无状态、可丢弃、可换规格的 microVM；所有持久状态都在外部 **Workspace** 里。

核心模型（FSX / unDoc 模式）：

- **Workspace = 唯一事实来源**，同时暴露两个面，指向同一个目录、同一份文件：
  - **API 面**：沙箱外直接 HTTP 读写/列目录，**零 Compute 也能用**；
  - **挂载面**：沙箱内通过 virtiofs **实时挂载**到 `/workspace`。
- Compute 只做三件事：`attach(workspace, spec?)`（向 Workspace 要一个实时挂载视图）→ `exec` → `detach`（立即销毁 VM、归还资源）。**不复制工作区镜像、不做 export、不解析存储格式。**
- **多写者**：同一 Workspace 可以同时挂载多台 Compute，API 也可以同时读写；沙箱**不持独占租约、不负责冲突合并**——并发写语义属于 Workspace/文件系统层。
- **Workspace 也是 Agent State**：每个 Workspace 内置 `.agent/state.json`，Agent 通过 API 和沙箱挂载面读写的是**同一份文件**。Agent 在零 Compute、换规格、跨步骤时都能把 Workspace 当作自己的持久状态来用，而不是把状态留在某台临时 VM 里。

## 实现语言：Go

控制面使用 **Go**（仅标准库，无第三方依赖），模块名 `agent-sandbox`：

- `cmd/sandboxd`：控制面 HTTP 服务；`cmd/bench`：基准测试 CLI；
- `internal/`：`models` / `workspace` / `runtime` / `pool` / `compute` / `metrics` / `httpapi` / `app` / `apierr` / `proptest`；
- 原 Python 原型（`sandboxd/`、`tests/`，约 2647 行）已删除，代码库只保留 Go 实现，避免两套控制面漂移。

选 Go 的原因：静态单二进制部署简单；goroutine + context 适合处理并发 VM 生命周期与超时；类型和接口约束让 runtime/pool 这类适配层更清晰；长期演进和运维更省心。

## 当前实现（v1）

真实后端在 Linux KVM 服务器 `<kvm-host>:~/agent-sandbox` 上运行，每台 Compute 对应：

- 一个 **Cloud Hypervisor v55.0** microVM（`--memory shared=on`、`--vsock`；空闲时不挂任何 Workspace）
- attach 时才启动一个 **virtiofsd 1.10.0**，`--shared-dir` 直接指向 Workspace 目录（实时挂载，无镜像复制），再通过 Cloud Hypervisor REST API `PUT /api/v1/vm.add-fs` **热插拔** virtio-fs 设备，最后让 guest 执行 `mount -t virtiofs workspace /workspace`
- 一份 per-VM 的 rootfs 拷贝（256MB 镜像约 60ms），避免多台 VM 并发写同一个 ext4
- Ubuntu 5.15 内核 + 自建 initramfs（加载 virtiofs/vsock/virtio_blk 模块，`switch_root`）
- vsock 上的 guest agent（复用 `~/microvm-test` 的 `/agent/main`）：JSON-lines，支持 `ping` / `exec`

### 预热池（warm pool）+ 热视图（hot view）

调研了常见的两类加速方案：**快照恢复**（Firecracker / Cloud Hypervisor snapshot，约百毫秒级）和**预热池**（预启动一批 VM，请求到来直接分配）。我们实现了两层：

1. **通用预热池**：池里的空闲 VM 已经启动、guest agent 可 ping，但**不绑定任何 Workspace**；attach 时从池里取一台，再启动该 Workspace 的 virtiofsd、热插拔 virtio-fs、guest 内挂载 `/workspace`（约 52ms）。
2. **热视图缓存（hot view）**：在后台用多余的通用预热 VM 提前把某个 Workspace 挂好（virtiofsd 已启动、`/workspace` 已挂载），按 `(spec, workspace)` 缓存，最多 8 个 workspace、每个 1 台。attach 命中热视图时**跳过 virtiofsd 启动 + 热插拔 + guest 挂载**，只剩控制面查表，`attach_ms ≈ 0.01ms`（约 5000x）。热视图只在预热池 target ≥ 3 时启用，并且至少保留 1 台空闲通用 VM 给即时请求，避免抢占突发容量。

- detach 仍然直接销毁 VM（避免上一条命令的状态污染），池在后台并行补充新 VM；热视图被取走后会在后台补一个新的；
- 池按 **spec** 划分，不按 Workspace 划分；池空时自动回退冷启动；
- 代价是每台空闲 `cpu.small` 占 512MB 内存 + 一份 rootfs 拷贝，池大小需要按突发并发和补充速度（约 0.6s/台）权衡；热视图额外占内存（每个 workspace 1 台）。

实测（服务器 192 核 / 251GB，`./bin/bench-go`）：

| 场景 | attach_ms | first_output_ms | exec_ms | handoff_ms | wall_ms |
|---|---|---|---|---|---|
| 冷启动（无预热池）5 次均值 | 871.57 | 35.73 | 36.15 | 61.78 | 969.57 |
| 通用预热池 size=5，5 次全部命中（含热视图） | 51.35 / **0.01** / **0.01** / **0.01** / 52.09；均值 20.69，p50 0.01 | 37.45 | 38.06 | 59.20 | 117.99 |
| 突发 4 并发 vs 池 size=2 | 2 次通用预热命中 51.55 / 52.66ms；2 次回退冷启动 894.8 / 912.48ms | 36.85 | 37.56 | 70.82 | 1015.93（burst 总墙钟） |

通用预热 attach 的 `attach_ms` 拆开是：virtiofsd 启动 ~6ms + `add-fs` 热插拔 ~1.5–2ms + guest 内挂载 ~40–47ms（偶发一次 ~90ms）。预热池 size=5 并行填充约 926ms；消耗一个槽位后后台补充约 655ms。

**关于“100x faster”的边界**：热视图能把 `attach_ms` 从 ~52ms 降到 ~0.01ms（>100x），但它只消除 attach 阶段的挂载成本；`first_output_ms`（~37ms）仍主要花在 guest agent 进程拉起命令，`handoff_ms`（~50–70ms）花在销毁 Cloud Hypervisor + virtiofsd，所以端到端 `wall_ms` 只能从 ~150ms 降到 ~100ms。要端到端 100x 需要改 guest agent（例如原生 mount/exec 路径）或换更轻的执行后端，不是控制面能单独做到的。

### 与其他沙箱的同机实测对比

`cmd/compare` 在同一台服务器、同一个 Workspace 目录、同一条 `cat plan.md` 命令、1 vCPU / 512MB 限制下，对比：

- **我们**：Cloud Hypervisor + virtiofs，Workspace 目录直接热挂载；
- **Docker + runc**：容器 bind mount 同一 Workspace 目录（仅 namespace/cgroup 隔离，不是安全沙箱）；
- **Docker + gVisor `runsc`**：用户态内核沙箱 + bind mount（当前 Docker 注册的默认 `systrap` 平台，非 microVM）。

容器全部通过 Docker HTTP API 驱动（不走 `docker` CLI，避免把 CLI 启动开销算进去）；冷启动和预启动场景各 5 次。结果（均值 ms，服务器 192 核 / 251GB，2026-12-29 复测）：

| 系统 | 冷启动 attach | 冷启动 first_output | 冷启动 wall | 预启动 attach | 预启动 first_output | 预启动 wall |
|---|---:|---:|---:|---:|---:|---:|
| 我们（microVM + virtiofs） | 860.47 | 35.29 | 952.40 | 0.02 | 39.06 | **96.19** |
| Docker + runc | **138.47** | 52.80 | **261.85** | 0 | 53.52 | 117.08 |
| Docker + gVisor `runsc` | 573.20 | **33.36** | 685.22 | 0 | **30.28** | 127.05 |

补充：

- **通用预热（workspace 无关）**：我们池内 VM 已启动但未挂 Workspace，attach 时才 virtiofsd + 热插拔 + 挂载，实测 attach 49.91ms、first_output 36.28ms、wall 132.94ms。**容器没有等价能力**：Docker bind mount 只能在 create/start 时确定，不能在已启动容器上热挂载一个新 Workspace；容器想换 Workspace 必须重新 create/start（即冷启动 138ms / 573ms）。这是 virtiofs 热插拔带来的实质差异。
- **建池成本**（5 个并行）：runc 194ms，gVisor 669ms，我们通用预热池 913ms；我们的热视图还需要先用掉一次通用预热并在后台完成 ~50ms 的挂载。
- **exec 路径**：gVisor 的 `first_output` 30.28ms 比我们的 39.06ms 快约 9ms，主要因为我们的 guest agent 是 Node.js 单文件 + vsock 协议 + shell 拉起；`handoff` 我们 56ms，gVisor 约 94ms。
- **功能边界**：runc/gVisor 的 bind mount 直接共享宿主内核文件系统，没有我们“Workspace API 面（零计算读写）+ virtiofs 挂载面”的双访问面；runc 不是面向不可信代码的安全沙箱，gVisor 是用户态内核沙箱，我们是 KVM microVM。我们的 guest 是 Alpine，容器镜像是 `ubuntu:24.04`，这也会影响少量启动/exec 时间。
- **没纳入实测的**：E2B/Modal 需要账号/API key，Daytona/CubeSandbox 自托管需要 root 或更重的编排栈（当前服务器无 sudo）；Firecracker 裸 VMM 不支持 virtiofs，放进这个场景会改变存储语义，因此不混进同一张表。

结论：**冷启动我们比容器慢（microVM 启动成本），但通用预热 50ms attach 和热视图 96ms 端到端 wall 是我们相对容器沙箱的优势；gVisor 在 exec 延迟上略快，但隔离模型和存储语义不同。**

本地 Windows/WSL 没有 `/dev/kvm`，所以本地测试用 `LocalRuntime`（普通子进程，**不是沙箱**）验证控制面；真实 microVM 与预热池/热视图测试在服务器上跑（`SANDBOXD_TEST_VM=1`）。

### Workspace 作为 Agent State

Workspace 暴露成 API，主要是**给 Agent 用**：我们希望 Workspace 成为 Agent State 的一部分，而不是只做一个文件仓库。为此在 Workspace 层补充了 Agent 友好的状态与文件操作：

- **统一状态文件**：`<workspace>/.agent/state.json`，API 面（`GET/PUT/PATCH /workspaces/{id}/state`）和挂载面（guest 内 `/workspace/.agent/state.json`）指向同一份文件。
- **ETag 乐观并发**：`ETag` 是状态文件原始字节的 SHA-256；`PUT/PATCH` 支持 `If-Match` / `If-None-Match`。冲突返回 `409 state_conflict`，并带 `current_etag`，Agent 可以重新读取后重试，而不是静默覆盖别人的状态。
- **PATCH 合并语义**：`PATCH` 使用 RFC 7396 JSON merge-patch，递归合并对象，值为 `null` 删除键；适合 Agent 只更新 `phase`、`step`、`notes` 等字段。
- **挂载面同样生效**：Compute 在 guest 内直接写 `.agent/state.json` 会改变 ETag，API 侧下一次条件写能检测到；API 写的状态也能立刻在 guest 挂载里读到。API 并发 CAS 在 Workspace 层串行化，不依赖 Compute 租约。
- **Agent 文件操作**：新增 `GET /workspaces/{id}/tree`、`DELETE /workspaces/{id}/files`（支持目录递归删除）、`POST /workspaces/{id}/move`（重命名/移动），方便 Agent 一次看清工作区结构并整理产物。
- **`wsctl` CLI**：面向 Agent 的薄封装，环境变量 `SANDBOXD_URL` 指向服务。示例：

```bash
export SANDBOXD_URL=http://127.0.0.1:8787
wsctl state get demo
wsctl tree demo
wsctl read demo plan.md
wsctl state patch demo '{"phase":"done","result":"result.txt"}'
wsctl write demo notes.txt <<< "hello"
wsctl exec demo "echo compute-ok > proof.txt" --spec cpu.small
wsctl attach demo --spec cpu.large   # 返回 compute_id
wsctl exec-on <compute_id> "cat .agent/state.json"
wsctl detach <compute_id>
```

### 两层 Agent 测试

1. **确定性 Agent 执行层（不依赖 LLM）**：`internal/agent/scripted.go` 的 `RunDeterministic` 按固定脚本走完整 Agent 流程：
   - 仅用 API 面（零 Compute）初始化状态、读 `plan.md`、列目录；
   - 一次性 `/exec` 挂 `cpu.small` 写工作日志，结束后确认没有 Compute 处于 attached；
   - 用 `PATCH + If-Match` 推进状态；模拟第二个写者并发修改，Agent 用旧 ETag 得到 `409 state_conflict`，重新读取后重试；
   - 换 `cpu.large` 一次性 `/exec`，在 guest 内通过挂载面读到 `.agent/state.json`，修复 `calc.sh` 并产出 `result.txt`；
   - 显式 `attach → exec-on → detach` 切换 `cpu.small` / `cpu.large`，最后在零 Compute 状态下验证状态、文件和目录树。
   
   运行：

   ```bash
   # 本地假后端（LocalRuntime，不依赖 KVM）
   go test ./internal/agent -run TestDeterministicAgentLocal -v
   # 服务器真实 Cloud Hypervisor microVM
   SANDBOXD_TEST_VM=1 go test ./internal/agent -run TestDeterministicAgentRealVM -v
   ```

2. **真实 Agent 集成层**：`internal/agent/real_test.go` 启动（或连接外部）`sandboxd`，把 `wsctl` 放进 `PATH`，调用真实 Agent CLI，让模型自己根据提示使用 `wsctl` 完成任务，然后验证 `result.txt`、`compute-proof.txt`、状态 `phase=done`、目录树，以及没有残留 attached Compute。

   ```bash
   # 连接已启动的真实 microVM sandboxd（或去掉 EXTERNAL_URL，配合 SANDBOXD_TEST_VM=1 自启动）
   SANDBOXD_TEST_REAL_AGENT=1 \
   SANDBOXD_EXTERNAL_URL=http://127.0.0.1:8787 \
   SANDBOXD_REAL_AGENT_BIN=claude \
   SANDBOXD_WSCTL=$PWD/bin/wsctl \
   go test ./internal/agent -run TestRealAgentIntegration -v
   ```

   可用环境变量：`SANDBOXD_REAL_AGENT_BIN`（Agent CLI，默认 `opencode`）、`SANDBOXD_REAL_AGENT_MODEL`、`SANDBOXD_REAL_AGENT_CMD`（自定义 shell 命令）、`SANDBOXD_WSCTL`、`SANDBOXD_EXTERNAL_URL`、`SANDBOXD_TEST_VM=1`。Claude CLI 在隔离测试目录中使用 `--permission-mode bypassPermissions --allowedTools 'Bash(*)'` 以允许调用 `wsctl`；Windows 下测试会把 npm 的 `claude.cmd` shim 解析到真正的 `claude.exe`，避免多行 prompt 被 cmd 截断。

   实测（2026-12-29）：Windows 本地 Claude CLI 2.1.358 通过 SSH 隧道连接服务器上的真实 Cloud Hypervisor microVM `sandboxd`，`TestRealAgentIntegration` **PASS（16.78s）**；服务器上的 OpenCode 1.19.6 因现有模型凭据过期/无效、部分模型请求挂起，未能作为本次真实 Agent 的可用后端，测试本身不绑定具体 Agent CLI。

### 属性测试与不变量

- 历史修复的 bug 都转成了 Go 属性测试（`internal/*/properties_test.go`，固定 seed，可用 `PROP_SEED` 重放）：路径逃逸/嵌套 symlink 逃逸、Clone 泄漏 symlink 目标、并发写原子性、负耗时、pause/resume 路由、热插拔端点与参数、预热池槽位守恒、热视图边界与销毁等。
- 隐式不变量、证明/反例记录在 [INVARIANTS.md](INVARIANTS.md)；其中发现的 2 个真实反例（嵌套 symlink 逃逸、Clone 复制外部 symlink 内容）已修复并加了属性测试。

## 目录结构

```
go.mod                         Go 模块（module agent-sandbox，stdlib only）
cmd/
  sandboxd/main.go             Go 控制面服务入口
  bench/main.go                Go 性能基准（冷启动 / 预热池 / 补充 / 突发）
  compare/main.go              同机对比基准（我们 vs Docker runc vs gVisor runsc）
  wsctl/main.go                面向 Agent 的 Workspace API CLI
internal/
  apierr/                      统一 API 错误（status + code + message + details）
  models/                      Spec 定义（cpu.small / cpu.large / gpu.render）
  workspace/                   Workspace = 目录 + 文件 API（无租约、多写者）；state.go 提供 .agent/state.json + ETag CAS + merge-patch + tree/delete/move
  agent/                       Agent 客户端 + 确定性脚本 Agent + 确定性/真实 Agent 两层测试
  runtime/                     Runtime 接口 + LocalRuntime（假）+ CloudHypervisorRuntime（真 microVM + virtiofsd + vsock + 热插拔）
  pool/                        WarmPool：通用预热池 + 后台补充 + 按 (spec, workspace) 的有界热视图缓存
  compute/                     ComputeManager：attach / exec / detach / destroy / 一次性 exec
  metrics/                     attach_ms / first_output_ms / exec_ms / handoff_ms / warm_hit_rate 汇总
  proptest/                    确定性属性测试小工具（固定 seed，可重放）
  app/                         组装 store / runtime / pool / compute
  httpapi/                     stdlib HTTP API（默认 127.0.0.1:8787）
```

服务器 `~/agent-sandbox` 额外有：

```
bin/cloud-hypervisor                          Cloud Hypervisor v55.0 静态二进制
bin/sandboxd-go                               Go 控制面二进制
bin/bench-go                                  Go 基准二进制
bin/compare                                   同机对比基准二进制
bin/wsctl                                     面向 Agent 的 Workspace CLI 二进制
vendor/go/bin/go                              Go 1.27.5 工具链（服务器上编译用）
vendor/virtiofsd/usr/libexec/virtiofsd        Rust virtiofsd 1.10.0
vendor/kernel/boot/vmlinuz-5.15.0-217-generic Ubuntu 5.15 内核
vendor/kernel/lib/modules/...                 virtiofs / vsock / virtio_blk 模块
images/initramfs.cpio.gz                      自建 initramfs（busybox + 模块 + /init）
images/rootfs.ext4                            现有 guest rootfs（Alpine + /agent/main）
```

## 运行

### 本地 WSL（Go，假后端，只验证控制面）

WSL 里已装 Go 1.27.5 到 `~/go-toolchain/go`（避免导出 `$PATH`，因为 Windows PATH 里的括号会破坏 WSL bash 调用）：

```bash
cd /path/to/agent_sandbox
GO=$HOME/go-toolchain/go/bin/go
GOCACHE=/tmp/gocache GOPATH=/tmp/gopath $GO test ./...
GOCACHE=/tmp/gocache GOPATH=/tmp/gopath $GO run ./cmd/sandboxd --runtime local --port 8787
```

`cmd/bench` 固定使用真实 `cloud-hypervisor` runtime，需要 `/dev/kvm`，所以只在服务器上运行。

### 服务器（真实 microVM）

```bash
ssh <user>@<kvm-host>
cd ~/agent-sandbox
export PATH=$HOME/agent-sandbox/vendor/go/bin:$PATH

# 编译 Go 控制面、基准与 Agent CLI
go build -o bin/sandboxd-go ./cmd/sandboxd
go build -o bin/bench-go ./cmd/bench
go build -o bin/compare ./cmd/compare
go build -o bin/wsctl ./cmd/wsctl

# Go 测试（本地假后端 + 真实 microVM；真实用例需 SANDBOXD_TEST_VM=1）
go test ./...
SANDBOXD_TEST_VM=1 go test ./... -v

# 确定性 Agent 层（真实 microVM）
SANDBOXD_TEST_VM=1 go test ./internal/agent -run TestDeterministicAgentRealVM -v
# 真实 Agent 集成层（需要可用 Agent CLI，见上文）
SANDBOXD_TEST_REAL_AGENT=1 SANDBOXD_REAL_AGENT_BIN=claude \
  SANDBOXD_WSCTL=$PWD/bin/wsctl go test ./internal/agent -run TestRealAgentIntegration -v

# 真实 microVM 性能基准（冷启动 / 预热池 / 补充 / 突发）
./bin/bench-go

# 同机对比（需要 Docker、runc、gVisor runsc；直接走 Docker API）
./bin/compare

# 启动 Go HTTP 服务（可开启预热池；target≥3 时自动启用热视图缓存）
./bin/sandboxd-go --runtime cloud-hypervisor --host 127.0.0.1 --port 8787 \
  --warm-pool cpu.small=2,cpu.large=1
```

同步本地代码到服务器：

```bash
scp -r go.mod cmd internal README.md INVARIANTS.md <user>@<kvm-host>:~/agent-sandbox/
```

## HTTP API 速查

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/health` | 运行状态、runtime 名称、预热池状态 |
| GET | `/pool` | 预热池状态（idle / target / spawning / hot / hot_spawning） |
| POST | `/pool/warm` | 阻塞直到预热池填满（`{"timeout": 60}`） |
| POST | `/workspaces` | 创建 Workspace（`{"id": "demo"}`，可省略） |
| GET | `/workspaces` | 列出 Workspace 与 Compute |
| GET | `/workspaces/{id}` | 查看 Workspace |
| DELETE | `/workspaces/{id}` | 删除 Workspace |
| PUT | `/workspaces/{id}/files?path=plan.md` | 直接写文件（零 Compute 可用；Compute 挂着时也可写） |
| GET | `/workspaces/{id}/files?path=plan.md` | 直接读文件 |
| GET | `/workspaces/{id}/list?path=` | 列目录 |
| GET | `/workspaces/{id}/tree?path=` | 递归列出目录树（不跟随 symlink） |
| DELETE | `/workspaces/{id}/files?path=&recursive=1` | 删除文件/目录（目录递归需 `recursive=1`） |
| POST | `/workspaces/{id}/move` | 移动/重命名：`{"from":"a","to":"b","overwrite":false}` |
| GET | `/workspaces/{id}/state` | 读取 Agent 状态 `.agent/state.json`（支持 `If-None-Match` → 304） |
| PUT | `/workspaces/{id}/state` | 覆盖 Agent 状态（JSON 对象；支持 `If-Match` / `If-None-Match: *`） |
| PATCH | `/workspaces/{id}/state` | 合并更新 Agent 状态（RFC 7396 merge-patch，`null` 删除键；支持 `If-Match`） |
| POST | `/workspaces/{id}/clone` | 复制 Workspace（占位） |
| POST | `/exec` | `{"workspace":"demo","branch":"feature/login","cmd":"cat plan.md","spec":"cpu.small","keep":false}`；一次性 attach→exec→detach；也支持 `argv`、`cwd`、`env`、`timeout`、`max_output_bytes` |
| POST | `/computes` | 显式 attach：`{"workspace":"demo","spec":"cpu.large","branch":"feature/login"}`，返回 compute + attach_ms |
| POST | `/computes/{id}/exec` | 在 keep 住的 Compute 上继续执行 |
| POST | `/computes/{id}/detach` | 销毁 VM + virtiofsd，释放资源 |
| POST | `/computes/{id}/destroy` | 强制销毁 |
| GET | `/computes` | 查看 Compute 列表 |
| GET | `/metrics` | 延迟汇总 + 原始记录 |

`spec` 可省略，默认 `cpu.small`；`gpu.render` 在 v1 返回 501。

### 按分支挂载 AgentFS（virtiofs 直通）

`agentfsd` 同时提供 `--fuse-root <mainFuseRoot>` 与 `--fuse-branch-root <branchFuseRoot>` 时，`sandboxd` 可用 `-branch-mount-root <branchFuseRoot>`（或环境变量 `SANDBOXD_BRANCH_MOUNT_ROOT`）启用分支挂载；需与 `-fs-url`、`-mount-root` 一起配置。

- `POST /computes` 与 `POST /exec` 新增可选 `"branch"` 字段；省略或 `"main"` 归一化为 `main`，挂载源仍是 `<mount-root>/<wsID>`（行为与旧版完全一致）。非 `main` 分支挂载源为 `<branch-mount-root>/<wsID>/<url.PathEscape(branch)>`（例如 `feature/login` → `feature%2Flogin`），`ComputeInfo.Branch` / `ExecResponse.Branch` 返回归一化分支名。
- 分支必须先由 Agent 直接调用 AgentFS HTTP（`POST /v1/workspaces/{id}/branches`）创建；`sandboxd` 只通过 `GET /v1/workspaces/{id}/branches` 元数据校验存在性，不存在返回 HTTP 404 `branch_not_found`。未配置分支挂载根或本地模式请求非 `main` 分支返回 HTTP 400 `branch_mount_not_configured`。`sandboxd` 的 `/workspaces/{id}/files`、`/state` 等接口不变，仍只操作 `main`；Agent 读写分支文件/建删分支直接调 AgentFS HTTP（`?branch=`）。
- 热视图 key 变为 `(spec, workspaceID, branch)`；`EvictWorkspace` 仍驱逐该工作区全部分支的热视图。
- 文件数据通路为 `VM → virtiofs → virtiofsd → 宿主机分支 FUSE → agentfsd`，**文件字节不经过 `sandboxd` 进程内存**（`sandboxd` 只做控制面编排）。注意分支根目录本身不允许 `chmod` / `rename` / `unlink` / `rmdir` / `setattr`（EPERM），分支内部普通文件与子目录读写正常。
- 分支挂载面 `.agent` 只读取决于工作区创建时的 `readonly_prefixes` 是否包含 `/.agent`：`sandboxd` 的 `POST /workspaces`（`workspace.Store.Create`，FS 模式）会自动传 `readonly_prefixes: ["/.agent"]`；绕过 `sandboxd` 直接调用 `agentfsd` `POST /v1/workspaces` 的调用方必须自行传 `"readonly_prefixes":["/.agent"]`，否则 `.agent` 不返回 `EROFS`。配置后 guest 写 `/workspace/.agent/...` 返回 `EROFS`（`Read-only file system`），API `/state` 写入仍对 guest 实时可见。
- guest 用普通 `>` 覆盖写入更短内容依赖 `agentfsd` 包含 FUSE Setattr handle truncate 修复（分支 `fix/fuse-setattr-truncate`）；旧版 `agentfsd` 覆盖成更短内容时可能残留旧尾部字节。

## 指标口径

- **attach_ms**：从 attach 请求开始，到 VM 可执行命令且 Workspace 已实时挂载到 `/workspace`。冷启动包含 microVM 启动；预热池命中时包含从池取出 + virtiofsd 启动 + `add-fs` 热插拔 + guest 内挂载（拆分见 `attach_breakdown`：`virtiofsd_ms` / `hotplug_ms` / `mount_ms`）。
- **first_output_ms**：从 exec 请求发出，到收到第一帧输出（近似“命令读到工作区第一份数据”）；无输出的命令为 `null`。
- **exec_ms**：从 exec 请求发出，到收到 `exec_result`。
- **handoff_ms**：从命令进程退出，到 Cloud Hypervisor 与 virtiofsd 进程都退出、run 目录清理完成（资源已归还）。
- **wall_ms**：一次性 `/exec` 的总耗时。

服务器实测（`demo_vm`，冷启动、无预热池）：`attach_ms ≈ 800–840ms`，`cat` 的 `first_output_ms ≈ 36ms`，`handoff_ms ≈ 78ms`，一次性 exec 总耗时约 `0.9–1.0s`。开启预热池后 `attach_ms ≈ 51ms`，一次性 exec 总耗时约 `0.16s`（详见上表）。

## 已知限制（v1 故意砍掉的）

- **预热池按 spec 维护、不含快照恢复**：空闲 VM 需要常驻内存（每台 `cpu.small` 512MB）；池空或突发超过池大小时回退冷启动（~800ms）；detach 后不复用脏 VM，后台并行补充约 0.6s/台。Cloud Hypervisor 快照恢复（`--restore`）尚未接入，后续可用于进一步降低补池成本/内存占用。
- **无内存快照**：`pause` / `resume` 返回 501，v2 再做。
- **无 GPU 直通**：`gpu.render` 返回 501；Cloud Hypervisor 本身支持 VFIO，但 v1 未接。
- **rootfs 每 VM 拷贝一份**：约 60ms，后续可改为只读 root + overlay / reflink。
- **Workspace 是普通目录**：没有版本化、CoW 快照、冲突合并；普通文件的多写者目前是宿主机文件系统的 last-writer-wins（API 写用临时文件 + 原子 rename）。`.agent/state.json` 通过 API 写时有 ETag CAS / merge-patch，但挂载面直接写仍绕过 ETag（API 侧后续条件写能检测到 ETag 变化）。
- **单机**：无跨节点调度；Compute 元数据在内存里，服务重启后丢失（VM 进程会成为孤儿，需要 reaper）。
- **rootfs inittab 仍尝试挂载旧的 `/dev/vdb`**：启动日志里有一条无害的 mount 失败；预热 VM 启动时 initramfs 也会尝试挂载尚不存在的 virtiofs（失败后继续），attach 时再热插拔并挂载；后续重做 rootfs/initramfs 时清理。

## 下一步

1. 进一步降低 `attach_ms`：预热池里的 guest 内挂载 ~42ms 是大头，可让 guest agent 监听热插拔事件自动挂载，或用快照恢复替代/补充预热池。
2. Workspace 层补多写者语义：版本、冲突合并/CRDT/文件锁策略放在 Workspace，而不是 Compute。
3. 将 `wsctl` / Workspace API 封装为 MCP 工具或 Agent SDK，进一步降低 Agent 把 Workspace 当作自身状态的接入成本。
4. GPU 规格：Cloud Hypervisor VFIO 直通 + 按需挂载。
5. v2 内存快照 `pause` / `resume`。
6. reaper：服务重启后清理孤儿 VM / virtiofsd / run 目录。
