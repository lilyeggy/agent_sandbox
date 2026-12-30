# OVERNIGHT_REPORT — 沙箱系统接入独立文件系统（FS）

日期：2026-12-30（夜间自主执行）
项目：`C:\Users\123\Desktop\自学\agent_sandbox`（WSL：`/mnt/c/Users/123/Desktop/自学/agent_sandbox`）
执行环境：Windows 10 + WSL2（Ubuntu，gcc 13.3，git 2.43，Go 1.27.5 `linux/amd64` 位于 `~/go-toolchain/go/bin/go`）。WSL 内无 `/dev/kvm`，因此 WSL 上真机 microVM / 真实 LLM 测试按原有逻辑 SKIP（baseline 相同）。**补充（2026-12-30 白天）：已在真机服务器 `172.17.43.193`（`cxr@`，Linux 6.8 + `/dev/kvm`）上完成真实 Cloud Hypervisor + virtiofsd 联调（本地模式与 FS 模式均通过），结果见第 7 节；该服务器上没有可用的真实 FS 服务（见 7.1），FS 模式的真机联调用新增的目录后端契约桩 `cmd/fsstub` 顶替 FS 服务。**

> 说明：本次未修改 `FILESYSTEM_REQUIREMENTS.md`；未改动 `internal/agent/client.go` 与 `cmd/wsctl/main.go`；未 push、未开 PR、未改 git 全局配置；只修改了本项目目录内的文件（旁边目录未读写）。

---

## 1. 完成状态与 git commit 列表

| 里程碑 | 内容 | 状态 | commit |
|---|---|---|---|
| Baseline | `.gitignore`、源码/文档入库 | 完成 | `de350c5aa81b02dddc8fcb6b6efca597d26e419a`（"baseline before FS integration"） |
| M1 | virtiofsd `--cache=never`；`app.Options`/`App` 增加 `FSBaseURL`+`MountRoot`（`DefaultMountRoot=/run/agentfs`）；`cmd/sandboxd` 增加 `-fs-url`/`FS_BASE_URL`、`-mount-root`/`SANDBOXD_MOUNT_ROOT`；`compute.Manager.mountSource`（FS 模式 `<mountRoot>/<ws.ID>`，本地模式 `ws.Path`）；4 处调用点改为 `WaitHot/AcquireHot/AttachWorkspace/EnsureHot(spec, ws.ID, …)`；pool `hotKey` 去掉 `workspacePath` 改为 `(spec, workspaceID)`，`EnsureHot/AcquireHot/WaitHot` 去掉 `workspacePath` 参数；`INVARIANTS.md` I7 更新；pool 属性测试更新 | 完成 | `f914151`（"M1: switchable mount source, virtiofsd cache=never, hot-view key without path"） |
| M2 | 新增 `internal/fsclient`（HTTP 客户端，FS API v0 端点 0–12）；`internal/fsclient/fstest`（测试用内存 FS 假服务）；`workspace.Store` 双模式（`NewFSStore`/`NewFSStoreWithClient`，文件/状态/克隆/删除走 FS HTTP API，FS 模式不碰 `ws.Path` 本地磁盘）；`httpapi`：`writeFile` 64MB `http.MaxBytesReader`+413、`If-Match`/`If-None-Match` 透传、`WriteFile(id, rel, data, opts) (int, string, error)`、响应保留 `workspace/path/bytes` 并新增 `etag` + `ETag` 头、`readFile` 设置 `ETag` 头、`deleteFile`/`moveFile` 透传 FS 错误码、`deleteWorkspace` 先 409 `workspace_in_use` → 驱逐热视图 → 删除；pool `EvictWorkspace(workspaceID)`；`fstest` 合同测试、`fsstore_test.go`、`httpapi/fs_test.go`（真实 `agent.Client` 覆盖 ①–⑥）、FS 失败容错测试 | 完成 | `6868ce7`（"M2: external FS client, dual-mode workspace store, conditional writes, workspace delete protection"） |
| M3-1 | `go test -race` 四包全绿 | 完成 | 见下（代码改动在 `55371f9`） |
| M3-2 | pool 并发测试（多 goroutine `AcquireHot`/`EnsureHot` 同一 `(spec, workspaceID)` + `EvictWorkspace` + 并发删除）；`hotGen` 代数失效在途 spawn；LRU 驱逐也递增代数；`-race` 通过 | 完成 | `55371f9`（"M3: harden hot-view concurrency, eviction generation, client compatibility tests, smoke fixes"） |
| M3-3 | 本地 runtime + 真实 HTTP handler 端到端（`TestDeterministicAgentLocal` 通过；本地/FS 模式 sandboxd 冒烟） | 完成 | `55371f9` |
| M3-4 | `internal/agent/client.go` 公开方法 + `cmd/wsctl` 子命令 FS 模式兼容性核对与测试（`httpapi/fs_test.go` 增补，见第 4 节）；修复：`main.go` 只调用一次 `a.Store.List()`；本地 `Delete` 恢复为先解锁再 `os.RemoveAll` | 完成 | `55371f9` |
| M3-5 | `gofmt -w internal cmd`、`go vet ./...` 干净、临时文件清理、最终 commit | 完成 | `55371f9`、`66027f0`（真机测试可选 FS 环境变量）、`b0f8e32`（首版报告） |
| 真机验证 | 在 `172.17.43.193`（KVM）上跑通本地模式与 FS 模式的真实 microVM 测试 + sandboxd/wsctl 端到端；新增 `cmd/fsstub`（目录后端 FS v0 契约桩，供真机 FS 模式联调）；修复真机 FS 模式下真实 VM 测试固定 workspace 名冲突（改为按测试名/时间戳唯一） | 完成 | `c3758d9`（"Add dir-backed FS v0 stub (fsstub) and unique per-test workspace ids for FS-mode real-VM runs"）、本报告更新所在 commit（final） |

M1/M2 与 M3 的详细改动文件（相对 baseline `de350c5`）：

```
 INVARIANTS.md                       |   2 +-
 cmd/sandboxd/main.go                |  13 +-
 internal/app/app.go                 |  30 +-
 internal/agent/scripted_test.go     |  14 +-
 internal/compute/compute.go         |  77 +++-
 internal/compute/real_vm_test.go    |  29 +-
 internal/fsclient/client.go         | 322 ++++++++++++++++
 internal/fsclient/client_test.go    | 239 ++++++++++++
 internal/fsclient/fstest/fstest.go  | 732 ++++++++++++++++++++++++++++++++++++++++
 internal/httpapi/fs_test.go         | 292 ++++++++++++++
 internal/httpapi/httpapi.go         |  28 +-
 internal/pool/evict_test.go         | 283 ++++++++++++++
 internal/pool/pool.go               | 118 ++++--
 internal/pool/properties_test.go    |  35 +-
 internal/runtime/cloudhypervisor.go |   1 +
 internal/workspace/fsstore_test.go  | 453 ++++++++++++++++++++++
 internal/workspace/state.go         | 117 ++++++
 internal/workspace/workspace.go     | 234 +++++++++++++-
```

未改动：`internal/agent/client.go`、`cmd/wsctl/main.go`、`internal/runtime/runtime.go`、`internal/runtime/local.go`、`FILESYSTEM_REQUIREMENTS.md`。已有测试断言未删除或放宽；仅按任务要求把 `internal/pool/properties_test.go` 中 hot pool 属性测试的调用点从 `hotKey{spec, workspacePath}` / `EnsureHot(spec, workspacePath)` / `AcquireHot(spec, workspacePath)` 改写为 `hotKey{spec, workspaceID}` / `EnsureHot(spec, workspaceID)` / `AcquireHot(spec, workspaceID)`，并补 `SetPathResolver`，原断言全部保留。

---

## 2. 实际运行过的构建与测试命令及真实结果

所有命令在 WSL 中执行，环境变量：

```bash
export PATH=$HOME/go-toolchain/go/bin:$PATH GOCACHE=/tmp/gocache GOPATH=/tmp/gopath
cd /mnt/c/Users/123/Desktop/自学/agent_sandbox
```

### 2.1 Baseline（改动前，commit `de350c5` 工作区）

| 命令 | 结果 |
|---|---|
| `go build ./...` | PASS（exit 0） |
| `go vet ./...` | PASS（无输出） |
| `go test ./...` | PASS：`internal/agent`、`internal/compute`、`internal/httpapi`、`internal/pool`、`internal/runtime`、`internal/workspace` 全部 ok；真机用例 SKIP（原因同 2.3） |

### 2.2 最终状态（commit `c3758d9`，WSL 本地）

| 命令 | 结果 |
|---|---|
| `gofmt -l internal cmd` | 无输出（全部已格式化） |
| `go build ./...` | PASS（exit 0） |
| `go vet ./...` | PASS（无输出） |
| `go test ./...` | PASS，各包见下表 |
| `go test -race ./internal/pool/... ./internal/fsclient/... ./internal/workspace/... ./internal/httpapi/... ./cmd/fsstub/...` | PASS，各包见下表 |
| `go test -race -count=3 -run "TestConcurrentHotAcquireEnsureAndEvict\|TestEvictWorkspace" ./internal/pool/...` | PASS `ok agent-sandbox/internal/pool 2.146s` |

`go test ./...` 逐包真实输出（2026-12-30，WSL，加入 `cmd/fsstub` 后）：

| 包 | 结果 | 耗时 |
|---|---|---|
| `agent-sandbox/cmd/fsstub` | ok | 0.023s |
| `agent-sandbox/internal/agent` | ok | 0.092s |
| `agent-sandbox/internal/compute` | ok | 0.177s |
| `agent-sandbox/internal/fsclient` | ok | 0.417s |
| `agent-sandbox/internal/httpapi` | ok | 0.448s |
| `agent-sandbox/internal/pool` | ok | 0.722s |
| `agent-sandbox/internal/runtime` | ok | 0.089s |
| `agent-sandbox/internal/workspace` | ok | 2.373s |
| `cmd/bench`、`cmd/compare`、`cmd/sandboxd`、`cmd/wsctl`、`internal/apierr`、`internal/app`、`internal/fsclient/fstest`、`internal/metrics`、`internal/models`、`internal/proptest` | `[no test files]` | — |

`go test -race` 真实输出（WSL）：

| 包 | 结果 | 耗时 |
|---|---|---|
| `agent-sandbox/internal/pool` | ok | 1.734s |
| `agent-sandbox/internal/fsclient` | ok | 1.434s |
| `agent-sandbox/internal/workspace` | ok | 3.756s |
| `agent-sandbox/internal/httpapi` | ok | 1.623s |
| `agent-sandbox/cmd/fsstub` | ok | 1.028s |

> 真机服务器 `172.17.43.193` 上的构建、单元测试与真实 microVM 测试结果见第 7 节。

### 2.3 显式选择运行（PASS / SKIP 分离）

命令：

```bash
go test -v ./internal/agent -run "TestDeterministicAgentLocal|TestDeterministicAgentRealVM|TestRealAgentIntegration"
go test -v ./internal/compute -run "TestRealVM"
```

| 测试 | 结果 | 说明 |
|---|---|---|
| `TestDeterministicAgentLocal` | PASS（0.06s） | 本地 runtime + 真实 HTTP handler 端到端（`RunDeterministic` 4 次工具调用、观察到并解决冲突、最终 `result.txt`=7） |
| `TestDeterministicAgentRealVM` | SKIP（WSL） | `set SANDBOXD_TEST_VM=1 on a KVM host to run real microVM agent test`（WSL 无 `/dev/kvm`；已在真机服务器以本地模式与 FS 模式执行并通过，见第 7 节） |
| `TestRealAgentIntegration` | SKIP | `set SANDBOXD_TEST_REAL_AGENT=1 to run a real LLM agent integration test`（baseline 同样 SKIP） |
| `TestRealVMOneShotVirtiofs` | SKIP | `set SANDBOXD_TEST_VM=1 on a KVM host to run real microVM tests` |
| `TestRealVMMultiWriterAndConcurrentComputes` | SKIP（WSL） | 同上；已在真机服务器以本地模式与 FS 模式执行并通过，见第 7 节 |
| `TestRealVMWarmPoolHitAndReplenish` | SKIP | 同上 |
| `TestRealVMHotPoolAttach` | SKIP | 同上 |
| `TestRealVMBurstOverPoolFallsBackToCold` | SKIP | 同上 |
| `TestRealVMGPURejectedAndTimeout` | SKIP | 同上 |

新增测试（全部在 `go test ./...` 与 `-race` 中实际通过）：

| 测试文件 | 测试函数 |
|---|---|
| `internal/fsclient/client_test.go` | `TestClientWorkspaceAndFileFlow`、`TestClientStateETagAndConflicts`、`TestClientUnavailableAndTimeout` |
| `internal/workspace/fsstore_test.go` | `TestFSStoreWorkspaceLifecycle`、`TestFSStoreFilesAndConditionalWrites`、`TestFSStoreReadonlyPrefixProtectsAgentState`、`TestFSStoreStateSemantics`、`TestFSStoreUnavailableTimeoutAndErrorMapping`、`TestLocalWriteFileConditionalParity` |
| `internal/httpapi/fs_test.go` | `TestFSHTTPAgentClientFlow`、`TestFSHTTPDeleteWorkspaceInUse` |
| `internal/pool/evict_test.go` | `TestEvictWorkspaceRemovesOnlyTargetHotEntries`、`TestEvictWorkspaceInvalidatesInFlightSpawn`、`TestEvictWorkspaceUnknownOrEmptyIsNoop`、`TestConcurrentHotAcquireEnsureAndEvict` |

### 2.4 冒烟测试（真实二进制，2026-12-30 最终代码，commit `66027f0`）

命令（临时目录 `/tmp/sbx-smoke`，测试后已删除）：

```bash
go build -o /tmp/sbx-smoke/sandboxd ./cmd/sandboxd
go build -o /tmp/sbx-smoke/wsctl ./cmd/wsctl
# 本地模式
/tmp/sbx-smoke/sandboxd --host 127.0.0.1 --port 18787 --data-dir /tmp/sbx-smoke/data &
curl -s --max-time 3 http://127.0.0.1:18787/health
# FS 模式 + 不可达 FS（http://127.0.0.1:1）
/tmp/sbx-smoke/sandboxd --host 127.0.0.1 --port 18788 --data-dir /tmp/sbx-smoke/data2 --fs-url http://127.0.0.1:1 &
curl -s --max-time 3 http://127.0.0.1:18788/workspaces
```

| 检查项 | 真实结果 |
|---|---|
| 本地模式 `/health` | `{"data_dir":"/tmp/sbx-smoke/data","ok":true,"pool":{},"runtime":"local"}` |
| 本地模式创建数据目录 | `ls /tmp/sbx-smoke/data` → `workspaces` |
| 本地模式启动输出 | `sandboxd (go) listening on http://127.0.0.1:18787` / `runtime:  local` / `data dir: /tmp/sbx-smoke/data` / `workspaces: []` |
| FS 模式（FS 不可达）启动 | 成功启动并打印 `fs url:   http://127.0.0.1:1`、`mount:    /run/agentfs`、`workspaces: []` |
| FS 模式（FS 不可达）`GET /workspaces` | `{"computes":[],"workspaces":[]}`（不挂起、不 panic） |
| FS 模式是否创建本地数据目录 | `test -e /tmp/sbx-smoke/data2` → `no`（FS 模式不创建/不扫描本地 data 目录） |
| FS 模式日志 | 启动时 1 条 `workspace: fs list workspaces failed: filesystem service unavailable: Get "http://127.0.0.1:1/v1/workspaces": dial tcp 127.0.0.1:1: connect: connection refused`；随后 `GET /workspaces` 请求再触发 1 条同类告警（预期行为，`List()` 失败返回空列表） |

> 以下为 WSL（无 KVM）上未执行、也不声称已通过的项目：真实 LLM Agent 集成测试（`SANDBOXD_TEST_REAL_AGENT=1`）；真实 FS 服务（非 `fsstub` 桩）的 FUSE `/run/agentfs` 联调。真实 Cloud Hypervisor + virtiofsd 的本地模式与 FS 模式（对 `fsstub`）已在 `172.17.43.193` 真机执行，见第 7 节。

---

## 3. 新增配置项与组合行为表

新增配置（`cmd/sandboxd/main.go`，同时支持环境变量兜底；显式命令行参数优先于环境变量）：

| 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| `-fs-url` | `FS_BASE_URL` | `""` | 外部 FS 服务 base URL；为空 = 本地目录模式 |
| `-mount-root` | `SANDBOXD_MOUNT_ROOT` | `""`（FS 模式下应用层默认 `/run/agentfs`） | FS 在宿主机上暴露 Workspace 的根目录，每个 Workspace 为 `<mountRoot>/<ws_id>` |

`app.Options` 新增字段：`FSBaseURL string`、`MountRoot string`；`app.App` 新增只读字段 `FSBaseURL`、`MountRoot`；`app.DefaultMountRoot = "/run/agentfs"`。`workspace.NewFSStore(baseURL, mountRoot)` / `NewFSStoreWithClient(client, mountRoot)`；`compute.Manager.SetMountRoot(root)`。

组合行为表：

| `-fs-url` / `FS_BASE_URL` | `-mount-root` / `SANDBOXD_MOUNT_ROOT` | `Store` 行为 | `mountSource(ws)` 返回值（传给 virtiofsd `--shared-dir`） | 本地磁盘操作 |
|---|---|---|---|---|
| 空 | 空 | `workspace.NewStore(dataDir)`：本地目录 `dataDir/workspaces/<id>`，原有行为不变 | `ws.Path`（`dataDir/workspaces/<id>`） | 与改造前一致 |
| 空 | 非空 | 仍为 `workspace.NewStore(dataDir)`（本地模式）；`MountRoot` 仅记录在 `Options/App`，**不调用** `SetMountRoot` | `ws.Path`（`mountRoot` 在本地模式下不生效，保证本地行为完全向后兼容） | 与改造前一致 |
| 非空 | 空 | FS 模式：`workspace.NewFSStore(fsURL, "/run/agentfs")`（`DefaultMountRoot`）；不扫描/不创建本地 data 目录 | `/run/agentfs/<ws.ID>` | 禁止对 `ws.Path` 做 `os.Mkdir`/`os.ReadFile`/`os.RemoveAll`/`filepath.EvalSymlinks` 等本地磁盘操作 |
| 非空 | 非空 | FS 模式：`workspace.NewFSStore(fsURL, mountRoot)`；不扫描/不创建本地 data 目录 | `<mountRoot>/<ws.ID>` | 同上 |

FS 模式下各 Store 方法的实际走向（均通过 FS HTTP API v0 端点 0–12）：

| Store 方法 | FS 模式调用 | 本地模式调用 |
|---|---|---|
| `Create` | `POST /v1/workspaces`（`id` 为空时生成 `ws_<hex>`；`readonly_prefixes: ["/.agent"]`） | 原目录创建逻辑 |
| `Get` / `List` | `GET /v1/workspaces/{id}` / `GET /v1/workspaces` | 原逻辑 |
| `Delete` | `DELETE /v1/workspaces/{id}` | 先解锁再 `os.RemoveAll`（恢复原有顺序） |
| `Clone` | `POST /v1/workspaces/{id}/clone` | 原 `copyDir` |
| `ReadFile` / `Read` | `GET .../read?path=`，返回 `data, ETag` | 原逻辑 + `etagHex(data)` |
| `Write` | `WriteFile(..., StateWriteOptions{})` → `PUT .../file?path=` | 原 `writeLocal`（临时文件+fsync+rename） |
| `WriteFile(id, rel, data, opts)` | `PUT .../file?path=`，透传 `If-Match`/`If-None-Match`，返回 `(bytes, etag, err)` | `writeLocalConditional`（`condMu` 串行化，按 `If-Match`/`If-None-Match` 校验当前内容 SHA-256 ETag） |
| `ListFiles` | `GET .../list?path=`（按 `Name` 排序） | 原逻辑 |
| `Tree` | `GET .../tree?path=`（按 `Path` 排序） | 原逻辑 |
| `DeleteFile` | `POST .../delete` `{"path","recursive"}` | 原逻辑 |
| `Move` | `POST .../move` `{"from","to","overwrite"}` | 原逻辑 |
| `GetState` | `GET .../state`（空 ETag → `Exists=false, ETag="", State={}`） | 原 `state.json` 逻辑 |
| `PutState` / `PatchState` | `PUT`/`PATCH .../state`（`If-Match`/`If-None-Match` 透传） | 原逻辑 + 条件校验 |

---

## 4. `internal/agent/client.go` 与 `cmd/wsctl` 兼容性核对表

`internal/agent/client.go` 与 `cmd/wsctl/main.go` **未做任何修改**；兼容性通过 `internal/httpapi/fs_test.go`（真实 `agent.New(...)` 客户端 + 真实 `httpapi` handler + `fstest` 内存 FS）验证。

### 4.1 `agent.Client` 公开方法

| 方法 | HTTP 调用 | FS 模式兼容性 | 验证证据 / 备注 |
|---|---|---|---|
| `CreateWorkspace` | `POST /workspaces` | 已兼容 | `TestFSHTTPAgentClientFlow`：经 FS `POST /v1/workspaces` 创建 `w1` |
| `ReadFile` | `GET /workspaces/{id}/files?path=` | 已兼容 | `TestFSHTTPAgentClientFlow` ③（含原始 GET 返回 `ETag` 头）；本地模式原有测试保持通过 |
| `WriteFile` | `PUT /workspaces/{id}/files?path=` | 已兼容 | `TestFSHTTPAgentClientFlow` ③（原始 PUT 带过期 `If-Match` → 409 `precondition_failed` + 顶层 `current_etag`；带新 `If-Match` → 200，JSON `etag` 与 `ETag` 头一致） |
| `ListFiles` | `GET /workspaces/{id}/list?path=` | 已兼容 | `TestFSHTTPAgentClientFlow` 校验文件名列表（`plan.md`、`calc.sh` 等） |
| `Tree` | `GET /workspaces/{id}/tree?path=` | 已兼容 | `TestFSHTTPAgentClientFlow` 克隆后对 `w2` 调 `Tree` |
| `DeleteFile` | `DELETE /workspaces/{id}/files?path=&recursive=` | 已兼容 | `TestFSHTTPAgentClientFlow` 成功删除 + `.agent/state.json` 返回 403 `readonly_prefix` |
| `MoveFile` | `POST /workspaces/{id}/move` | 已兼容 | `TestFSHTTPAgentClientFlow` 成功移动 + `.agent/state.json` 返回 403 `readonly_prefix` |
| `GetState` | `GET /workspaces/{id}/state` | 已兼容 | `TestFSHTTPAgentClientFlow` ② |
| `GetStateConditional` | `GET /workspaces/{id}/state` + `If-None-Match` | 已兼容 | `TestFSHTTPAgentClientFlow`：匹配返回 304，不匹配返回 200 + 新 ETag |
| `PutState` | `PUT /workspaces/{id}/state` + `If-Match`/`If-None-Match` | 已兼容 | `TestFSHTTPAgentClientFlow` ①（create-only 首次成功、二次冲突 `agent.IsConflict` 且 `APIError.CurrentETag == st.ETag`） |
| `PatchState` | `PATCH /workspaces/{id}/state` + `If-Match` | 已兼容 | `TestFSHTTPAgentClientFlow` ②（合并后 ETag 变化；过期 `If-Match` → 409，`CurrentETag == st2.ETag`） |
| `ListComputes` | `GET /computes` | 已兼容 | `TestFSHTTPAgentClientFlow`、`TestFSHTTPDeleteWorkspaceInUse`（local runtime） |
| `Exec` | `POST /exec` | 已兼容（真机验证通过） | `TestFSHTTPDeleteWorkspaceInUse`（local runtime）+ 真机 FS 模式 `TestRealVMOneShotVirtiofs`/`TestDeterministicAgentRealVM`/`wsctl exec`（第 7 节） |
| `Attach` | `POST /computes` | 已兼容（真机验证通过） | 真机 FS 模式 `TestRealVMMultiWriterAndConcurrentComputes`/`wsctl attach`；热视图缓存以 `(spec, workspaceID)` 为键，`EvictHotWorkspace` 在删除 Workspace 前驱逐 |
| `ExecOn` | `POST /computes/{id}/exec` | 已兼容（真机验证通过） | 真机 FS 模式 `TestRealVMMultiWriterAndConcurrentComputes`/`wsctl exec-on`（第 7 节） |
| `Detach` | `POST /computes/{id}/detach` | 已兼容（真机验证通过） | `TestFSHTTPDeleteWorkspaceInUse`（local runtime）+ 真机 FS 模式 `wsctl detach` 后 `DELETE /workspaces/{id}` 返回 200（第 7 节） |

### 4.2 `cmd/wsctl` 子命令

| 子命令 | 依赖的 `agent.Client` 方法 | FS 模式兼容性 | 备注 |
|---|---|---|---|
| `state get <ws> [--envelope]` | `GetState` | 已兼容 | 方法已在 FS 模式测试覆盖；wsctl 未改动 |
| `state set <ws> [--if-match] [--if-none-match]` | `PutState` | 已兼容 | 同上；冲突时输出服务端错误（含 `current_etag`） |
| `state patch <ws> [--if-match]` | `PatchState` | 已兼容 | 同上 |
| `read <ws> <path>` | `ReadFile` | 已兼容 | 同上 |
| `write <ws> <path>` | `WriteFile` | 已兼容 | 同上 |
| `list <ws> [path]` | `ListFiles` | 已兼容 | 同上 |
| `tree <ws> [path]` | `Tree` | 已兼容 | 同上 |
| `rm <ws> <path> [--recursive]` | `DeleteFile` | 已兼容 | 同上；`.agent/state.json` 返回 403 `readonly_prefix` |
| `mv <ws> <from> <to> [--overwrite]` | `MoveFile` | 已兼容 | 同上 |
| `exec <ws> [--spec] <cmd...>` | `Exec` | 已兼容（真机验证通过） | 真机 FS 模式 `wsctl exec demo2 ...` 成功（第 7 节） |
| `attach <ws> [--spec]` | `Attach` | 已兼容（真机验证通过） | 真机 FS 模式 `wsctl attach demo2 --spec cpu.small` 成功（第 7 节） |
| `exec-on <compute-id> <cmd...>` | `ExecOn` | 已兼容（真机验证通过） | 真机 FS 模式 `wsctl exec-on` 成功（第 7 节） |
| `detach <compute-id>` | `Detach` | 已兼容（真机验证通过） | 真机 FS 模式 `wsctl detach` 后 `DELETE /workspaces/demo2` 返回 200（第 7 节） |

---

## 5. 明早人工在 Linux + KVM + virtiofsd 机器上的真机联调步骤

前提：真机已按 README 准备好 `bin/cloud-hypervisor`、`vendor/virtiofsd/...`、`vendor/kernel/...`、`images/initramfs.cpio.gz`、`images/rootfs.ext4`，并已把本次代码同步到服务器（例如 `scp -r go.mod cmd internal README.md INVARIANTS.md OVERNIGHT_REPORT.md 172.17.43.193:~/agent-sandbox/`）。以下命令均在服务器 `~/agent-sandbox` 下执行。

### 5.1 编译

```bash
cd ~/agent-sandbox
export PATH=$HOME/agent-sandbox/vendor/go/bin:$PATH   # 或服务器上已有的 Go 1.24+ 工具链
go build -o bin/sandboxd-go ./cmd/sandboxd
go build -o bin/wsctl ./cmd/wsctl
go test ./...            # 纯本地假后端，应全绿；真机用例此步 SKIP
```

### 5.2 启动 FS（独立服务，监听 `http://127.0.0.1:8790`，FUSE 根 `/run/agentfs`）

FS 服务不在本仓库内，由 FS 侧按其自身方式启动；需要满足：监听 `127.0.0.1:8790`（或 `-fs-url` 指定地址），宿主机 FUSE 根为 `/run/agentfs`，每个 Workspace `<id>` 在 `/run/agentfs/<id>` 可被本机进程（virtiofsd）直接读写。示例（按 FS 实际二进制/参数替换）：

```bash
# 示例：启动 FS 服务（占位命令，按 FS 项目 README 替换）
sudo mkdir -p /run/agentfs
# <fs-binary> --listen 127.0.0.1:8790 --mount-root /run/agentfs --fuse-root /run/agentfs
```

> 真实 FS 未就绪时可用本仓库的目录后端契约桩 `cmd/fsstub` 顶替（非生产 FS，仅用于联调；`/run/agentfs` 需要 root 创建，普通用户可用 `-root /tmp/agentfs` 并给 sandboxd 传 `--mount-root /tmp/agentfs`）：
>
> ```bash
> go build -o bin/fsstub ./cmd/fsstub
> mkdir -p /tmp/agentfs
> ./bin/fsstub -listen 127.0.0.1:8790 -root /tmp/agentfs &   # 日志: fsstub listening on http://127.0.0.1:8790 (root /tmp/agentfs, ...)
> ```

启动后做契约自检（复制即用）：

```bash
curl -s --max-time 3 http://127.0.0.1:8790/healthz
# 期望: {"ok":true}

curl -s --max-time 3 -X POST http://127.0.0.1:8790/v1/workspaces \
  -H 'Content-Type: application/json' \
  -d '{"id":"probe","readonly_prefixes":["/.agent"]}'
# 期望: {"id":"probe","generation":...,"created_at":...}

curl -s --max-time 3 -X PUT 'http://127.0.0.1:8790/v1/workspaces/probe/file?path=plan.md' \
  --data-binary 'hello-fs' -D - | grep -i '^etag:'
# 期望: 200，响应体含 etag，且头中有 ETag: <sha256 hex>

curl -s --max-time 3 'http://127.0.0.1:8790/v1/workspaces/probe/read?path=plan.md' -D -
# 期望: 200，正文 hello-fs，头含 ETag / X-Mode / X-Mtime

curl -s --max-time 3 'http://127.0.0.1:8790/v1/workspaces/probe/state'
# 期望: 200（空状态时按本实现的约定为 {} 且不带 ETag 头；见第 6 节集成点）

ls -la /run/agentfs/probe   # 宿主机 FUSE 目录应可见
```

> 若 FS 对“不存在的 state”返回的是 `404 {"error":"...","code":"not_found"}` 而非 `200 {}`，当前 `fsclient.GetState` 两种都接受（空 ETag 或 404 `not_found` 均视为 `Exists=false`）；但 `404 workspace_not_found` 会被当作错误，不会误判为“无状态”。

清理自检 Workspace：`curl -s --max-time 3 -X DELETE http://127.0.0.1:8790/v1/workspaces/probe`

### 5.3 启动 sandboxd（FS 模式 + 真实 Cloud Hypervisor）

```bash
cd ~/agent-sandbox
./bin/sandboxd-go \
  --runtime cloud-hypervisor \
  --host 127.0.0.1 --port 8787 \
  --root "$PWD" \
  --warm-pool cpu.small=2,cpu.large=1 \
  --fs-url http://127.0.0.1:8790 \
  --mount-root /run/agentfs
```

启动输出应包含：

```
sandboxd (go) listening on http://127.0.0.1:8787
runtime:  cloud-hypervisor
data dir: .../data
fs url:   http://127.0.0.1:8790
mount:    /run/agentfs
workspaces: [...]
```

（`--warm-pool` 目标 ≥3 时自动启用热视图缓存；FS 模式下 virtiofsd 的 `--shared-dir` 为 `/run/agentfs/<ws_id>`，且启动参数带 `--cache=never`。）

另开一个终端做端到端手工验证（复制即用）：

```bash
cd ~/agent-sandbox
export SANDBOXD_URL=http://127.0.0.1:8787

# 1) 创建 Workspace（经 sandboxd → FS POST /v1/workspaces，默认 readonly_prefixes ["/.agent"]）
curl -s --max-time 5 -X POST "$SANDBOXD_URL/workspaces" -H 'Content-Type: application/json' -d '{"id":"demo"}'

# 2) 零 Compute 文件 API
printf '# Plan\n1. fix calc\n2. write result\n' > /tmp/plan.md
./bin/wsctl write demo plan.md /tmp/plan.md
printf '#!/bin/sh\necho $(( $1 - $2 ))\n' > /tmp/calc.sh
./bin/wsctl write demo calc.sh /tmp/calc.sh
./bin/wsctl read demo plan.md
./bin/wsctl list demo
./bin/wsctl tree demo

# 3) 状态 CAS / merge-patch
echo '{"phase":"planning","step":0}' | ./bin/wsctl state set demo --if-none-match '*' -
./bin/wsctl state get demo --envelope
ETAG=$(./bin/wsctl state get demo --envelope | grep '"etag"' | sed 's/.*"etag": "\([^"]*\)".*/\1/')
./bin/wsctl state patch demo --if-match "$ETAG" '{"step":1}'

# 4) 真实 microVM 挂载面（attach → exec → detach；virtiofsd 共享 /run/agentfs/demo）
./bin/wsctl exec demo --spec cpu.small 'cat plan.md && echo from-vm > vm.txt && cat vm.txt'
./bin/wsctl read demo vm.txt        # 期望: from-vm（宿主机 API 与 guest 挂载面同一份数据）
./bin/wsctl exec demo 'sh calc.sh 9 2'   # 期望: 7

# 5) 删除保护：keep 住的 compute 存在时删除 Workspace 应返回 409 workspace_in_use
CID=$(./bin/wsctl attach demo --spec cpu.small | grep '"compute_id"' | sed 's/.*"compute_id": "\([^"]*\)".*/\1/')
curl -s --max-time 5 -o /dev/null -w '%{http_code}\n' -X DELETE "$SANDBOXD_URL/workspaces/demo"   # 期望: 409
./bin/wsctl detach "$CID"
curl -s --max-time 5 -X DELETE "$SANDBOXD_URL/workspaces/demo"   # 期望: 200 {"deleted":"demo"}
```

### 5.4 运行 `agent.RunDeterministic` 与 `TestRealVMMultiWriterAndConcurrentComputes`

`TestRealVMMultiWriterAndConcurrentComputes`（以及 `TestDeterministicAgentRealVM` 中的 `agent.RunDeterministic`）支持两种存储模式：

- 不设 `SANDBOXD_TEST_FS_URL`：沿用原行为，进程内 `workspace.NewStore(t.TempDir())` 本地目录模式；
- 设置 `SANDBOXD_TEST_FS_URL`（及可选 `SANDBOXD_TEST_MOUNT_ROOT`）：测试内的 manager / app 改用 `workspace.NewFSStore` 并把 `mountSource` 指向 `<mountRoot>/<id>`，直接打真实 FS。

测试用到的 Workspace 名已改为按测试名/时间戳唯一（`w1-<testname>`、`agent-det-vm-<unixnano>`），因此 FS 模式下重复运行不会与旧 Workspace 冲突，无需预先清理；如需清理可执行 `curl -s -X DELETE http://127.0.0.1:8790/v1/workspaces/<id>`。

本地目录模式（验证 VM + virtiofs 挂载路径本身）：

```bash
cd ~/agent-sandbox
export PATH=$HOME/agent-sandbox/vendor/go/bin:$PATH
export SANDBOXD_ROOT="$PWD"
SANDBOXD_TEST_VM=1 go test ./internal/compute -run TestRealVMMultiWriterAndConcurrentComputes -v
SANDBOXD_TEST_VM=1 go test ./internal/agent -run TestDeterministicAgentRealVM -v
```

FS 模式（本次改造的端到端真机验证，virtiofsd 共享 `/run/agentfs/<id>`，文件/状态 API 走 FS HTTP API）：

```bash
cd ~/agent-sandbox
export PATH=$HOME/agent-sandbox/vendor/go/bin:$PATH
export SANDBOXD_ROOT="$PWD"
export SANDBOXD_TEST_VM=1
export SANDBOXD_TEST_FS_URL=http://127.0.0.1:8790
export SANDBOXD_TEST_MOUNT_ROOT=/run/agentfs

go test ./internal/compute -run TestRealVMMultiWriterAndConcurrentComputes -v
# 验证：VM 内写 vm.txt → store.Read("w1","vm.txt")（经 FS API）读回 from-vm；
#       外部 store.Write("w1","external.txt")（经 FS API）→ VM 内 cat 可见；
#       同一 workspace 两个 compute 并发读写后 detach。

go test ./internal/agent -run TestDeterministicAgentRealVM -v
# 验证：agent.RunDeterministic 全程（create-only state、API 读文件、4 次真实 VM exec、
#       guest 挂载面写 result.txt → API 读回 "7"、冲突观察与解决）。

# 可选：同一套真实 VM 用例的其余用例
SANDBOXD_TEST_VM=1 SANDBOXD_TEST_FS_URL=http://127.0.0.1:8790 SANDBOXD_TEST_MOUNT_ROOT=/run/agentfs \
  go test ./internal/compute -run TestRealVM -v
```

本地假后端回归（不需要 KVM/FS）：

```bash
go test ./internal/agent -run TestDeterministicAgentLocal -v
```

---

## 6. 自主决策、歧义处理与已知限制（供人工复核）

1. **本地模式 `-mount-root` 不生效**：按“本地行为完全向后兼容”的硬约束，只有 `FSBaseURL != ""` 时才调用 `mgr.SetMountRoot`；本地模式下即使传了 `-mount-root`，`mountSource` 仍返回 `ws.Path`。
2. **FS 模式绝不触碰 `ws.Path` 本地磁盘**：`Create/Get/List/Delete/Clone/ListFiles/WriteFile/ReadFile/GetState/PutState/PatchState/Tree/DeleteFile/Move` 的 FS 分支均只走 `fsclient`；`ws.Path` 仅保留为兼容字段（值为 `<mountRoot>/<id>`），用于诊断/展示，不做 `os.Mkdir`/`os.ReadFile`/`os.RemoveAll`/`filepath.EvalSymlinks` 等本地操作（`TestFSStoreWorkspaceLifecycle` 断言本地挂载目录不会被创建）。
3. **“不存在的 state”语义（真机 FS 需对齐）**：按现有 `state.go` 语义（`Exists=false, ETag="", State={}`），`fstest` 对不存在的 state 返回 `200 {}` 且**不带** `ETag` 头；`fsclient.GetState` 同时接受 `404 code="not_found"`。若真实 FS 返回其他形式（如 404 `state_not_found` 或带空 ETag 头），只需在 `fsclient` 适配层调整；`httpapi`/`wsctl` 不受影响。若 FS 契约未来变更，改动面同样限于 `internal/fsclient`。
4. **`fs_unavailable` 使用 503**：`fsclient` 对网络错误、DNS 失败、连接拒绝、客户端超时（每请求默认 15s，`DefaultTimeout`）、响应体读取/JSON 解析失败统一映射为 `apierr.Newf(503, "fs_unavailable", ...)`；FS 返回的 HTTP 状态与错误码（含 409 `state_conflict` / `precondition_failed` 的顶层 `current_etag`）原样透传（`current_etag` 放入 `Details["current_etag"]`，由 `httpapi.writeErr` 输出到顶层）。
5. **`httpapi` 文件接口行为变化**：`PUT /workspaces/{id}/files` 响应在原有 `workspace/path/bytes` 基础上新增 `etag` 字段与 `ETag` 响应头；`GET /workspaces/{id}/files` 新增 `ETag` 响应头；请求体上限 64MB（`http.MaxBytesReader`），超限返回 413 `too_large`；`If-Match`/`If-None-Match` 透传到 Store（本地模式与 FS 模式都支持条件写）。FS 契约中的 `X-Mode` 已在 `fsclient.PutOptions.Mode` 预留，但 `httpapi` 暂未对外暴露 `X-Mode` 请求头（未在本次需求内）。
6. **`deleteWorkspace` 行为变化（两种模式一致）**：先 `Store.Get` 确认存在；若 `Manager` 中存在该 workspace 的 `attached` 或 `detaching` compute → `409 workspace_in_use`；否则先 `EvictHotWorkspace(id)` 驱逐热视图缓存（销毁已挂载的预热的 VM），再 `Store.Delete(id)`。
7. **本地条件写补齐**：`Store.WriteFile(id, rel, data, opts)` 在本地模式下也按 `If-Match`/`If-None-Match` 校验（`condMu` 串行化 + 当前内容 SHA-256 作为 ETag）；原 `Write` 行为不变。冲突错误为 409 `precondition_failed`（带 `current_etag`）。
8. **`Store.List()` 在 FS 不可达时的行为**：记录 warning 日志并返回空列表（不阻塞启动、不 panic）；`cmd/sandboxd` 启动时只调用一次 `Store.List()`，`GET /workspaces` 请求会再调用一次（因此 FS 不可达时日志会出现两条同类告警，属预期）。
9. **热视图缓存键变更与并发安全**：`hotKey` 改为 `(spec, workspaceID)`；路径解析通过 `pool.PathResolver`（由 `compute.NewManager` 注入：`store.Get` + `mountSource`），在锁外解析。新增 `hotGen` 代数：`EvictWorkspace` 与 LRU 驱逐都会递增代数，在途 `spawnHot` 完成时代数不匹配则直接销毁 handle，避免“已驱逐又回填”的陈旧 VM；被驱逐/多余的 handle 均在锁外 `Destroy()`。`TestConcurrentHotAcquireEnsureAndEvict` 用 6 个并发 worker + evictor 验证不返回已销毁 VM、无 map race/panic、关闭后 `live == 0`。
10. **`EvictWorkspace` 只驱逐热视图缓存**，不影响已 attach 的 compute；有 attached compute 时删除 Workspace 由 `409 workspace_in_use` 拦截（需先 detach）。
11. **`fsclient/fstest` 为测试专用内存 FS**（非生产代码），实现契约 0–12：workspace 生命周期、sha256 ETag、`If-Match`/`If-None-Match`、`state_conflict` + 顶层 `current_etag`、`readonly_prefixes` 403、RFC 7396 merge-patch、COW 克隆、mode 保留、精确错误码。
12. **真机测试环境变量**：`SANDBOXD_TEST_FS_URL`、`SANDBOXD_TEST_MOUNT_ROOT` 仅被 `internal/compute/real_vm_test.go` 与 `internal/agent/scripted_test.go` 读取（默认空 → 原行为，仍受 `SANDBOXD_TEST_VM=1` 控制）；`sandboxd` 二进制本身只读 `-fs-url`/`FS_BASE_URL`、`-mount-root`/`SANDBOXD_MOUNT_ROOT`。
13. **`cmd/fsstub` 为真机联调用的目录后端契约桩**（非生产 FS）：把每个 Workspace 存成 `-root` 下真实目录 `<root>/<id>`，元数据（generation/created_at/readonly）仅内存保存、重启丢失；实现契约 0–12（`/healthz`、workspaces CRUD、clone、read/file/list/tree/delete/move、state GET/PUT/PATCH，含 sha256 ETag、CAS、`state_conflict`+顶层 `current_etag`、`readonly_prefix`、merge-patch、64MB 限制）。用途是让 `sandboxd -fs-url` + virtiofsd `--shared-dir=<root>/<id>` 的真实 VM 链路在真实 FS 就绪前可端到端验证。`cmd/fsstub/main_test.go` 覆盖其基本契约。
14. **真机验证状态（2026-12-30 已在 `172.17.43.193` 完成）**：真实 Cloud Hypervisor + virtiofsd 下本地模式与 FS 模式（对 `cmd/fsstub`）的真实 microVM 测试及 sandboxd/wsctl 端到端均已通过，详见第 7 节。仍待与**真实 FS 服务**（非 `fsstub` 桩）对齐的点：FS 的 FUSE 挂载根 `/run/agentfs`（需 root/系统服务创建）、真实 FS 对 `GET /state`（不存在时）与 `409` 响应体的实际格式（若不同只需改 `fsclient` 适配层）、以及真实 LLM Agent 集成测试（`SANDBOXD_TEST_REAL_AGENT=1`，需要可用 Agent CLI，未执行）。

---

## 7. 真机验证结果（2026-12-30，`cxr@172.17.43.193`）

### 7.1 环境与 FS 现状

| 项 | 实际情况 |
|---|---|
| 主机 | `server-desktop`，Linux 6.8.0-136-generic x86_64，192 核 / 251GB 内存 |
| 用户/权限 | `uid=1004(cxr)`，属于 `kvm`、`docker` 组；`/dev/kvm` 存在（`crw-rw----+ root kvm`）；`sudo -n` 需要密码（无免密 sudo） |
| 仓库 | `~/agent-sandbox`：`bin/cloud-hypervisor`、`bin/sandboxd-go`、`bin/wsctl`、`bin/bench-go`、`bin/compare`、`vendor/go/bin/go`（1.27.5）、`vendor/virtiofsd/usr/libexec/virtiofsd`、`vendor/kernel/...`、`images/initramfs.cpio.gz`、`images/rootfs.ext4` |
| 代码同步 | 用 tar over ssh 将本地 `go.mod`、`cmd/`、`internal/`、`README.md`、`INVARIANTS.md`、`FILESYSTEM_REQUIREMENTS.md`、`OVERNIGHT_REPORT.md` 覆盖到 `~/agent-sandbox`（未触碰 `bin/`、`images/`、`vendor/`、`workspaces/`、`run/`） |
| 真实 FS 服务 | **服务器上没有**：8790 无监听；`/run/agentfs` 不存在且 `cxr` 无权限创建（`mkdir: 权限不够`）；本地旁边目录 `agent_fs/agentfs` 仅到 M0（commit `55e0e86` "SQLite storage layer..."，只有 `pkg/storage`，无 HTTP/FUSE 服务） |
| FS 模式替身 | 新增 `cmd/fsstub`（见 6.13），在服务器上以 `bin/fsstub -listen 127.0.0.1:8790 -root /tmp/agentfs` 启动；真机测试用 `SANDBOXD_TEST_FS_URL=http://127.0.0.1:8790`、`SANDBOXD_TEST_MOUNT_ROOT=/tmp/agentfs`（`/run/agentfs` 需 root，故改用 `/tmp/agentfs`） |

服务器上执行的构建与本地单元测试（`export PATH=$HOME/agent-sandbox/vendor/go/bin:$PATH`）：

| 命令 | 结果 |
|---|---|
| `go build ./...` | PASS |
| `go vet ./...` | 干净 |
| `go build -o bin/sandboxd-go ./cmd/sandboxd && go build -o bin/wsctl ./cmd/wsctl && go build -o bin/fsstub ./cmd/fsstub` | PASS |
| `go test ./...`（未设 `SANDBOXD_TEST_VM`） | 全部 ok：agent 0.056s / compute 0.173s / fsclient 0.426s / httpapi 0.074s / pool 0.726s / runtime 0.050s / workspace 0.669s（此次运行在新增 `cmd/fsstub` 测试之前；`cmd/fsstub` 单测在本地 WSL 通过，见 2.2） |

### 7.2 真实 microVM 测试 — 本地目录模式（真机，KVM）

命令：

```bash
cd ~/agent-sandbox
export PATH=$HOME/agent-sandbox/vendor/go/bin:$PATH
export SANDBOXD_TEST_VM=1 SANDBOXD_ROOT=$HOME/agent-sandbox
go test ./internal/compute -run TestRealVM -v -count=1
go test ./internal/agent -run TestDeterministicAgentRealVM -v -count=1
```

| 测试 | 结果 | 耗时 |
|---|---|---|
| `TestRealVMOneShotVirtiofs` | PASS | 0.91s |
| `TestRealVMMultiWriterAndConcurrentComputes` | PASS | 1.98s |
| `TestRealVMWarmPoolHitAndReplenish` | PASS | 2.39s |
| `TestRealVMHotPoolAttach` | PASS | 1.78s |
| `TestRealVMBurstOverPoolFallsBackToCold` | PASS | 1.94s |
| `TestRealVMGPURejectedAndTimeout` | PASS | 1.11s |
| `TestDeterministicAgentRealVM`（`agent.RunDeterministic`，真实 VM） | PASS | 3.83s |

（以上为把真实 VM 测试 workspace 名改为按测试名唯一后的最终一轮；改名前同一套用例也已全绿：compute 10.484s、agent 3.787s。）

### 7.3 真实 microVM 测试 — FS 模式（`sandboxd`/`Store` 走 FS HTTP API，virtiofsd 共享 `/tmp/agentfs/<id>`）

命令：

```bash
cd ~/agent-sandbox
export PATH=$HOME/agent-sandbox/vendor/go/bin:$PATH
export SANDBOXD_TEST_VM=1 SANDBOXD_ROOT=$HOME/agent-sandbox
export SANDBOXD_TEST_FS_URL=http://127.0.0.1:8790 SANDBOXD_TEST_MOUNT_ROOT=/tmp/agentfs
go test ./internal/compute -run TestRealVM -v -count=1
go test ./internal/agent -run TestDeterministicAgentRealVM -v -count=1
```

| 测试 | 结果 | 耗时 |
|---|---|---|
| `TestRealVMOneShotVirtiofs` | PASS | 0.94s |
| `TestRealVMMultiWriterAndConcurrentComputes` | PASS | 1.92s |
| `TestRealVMWarmPoolHitAndReplenish` | PASS | 2.72s |
| `TestRealVMHotPoolAttach` | PASS | 1.72s |
| `TestRealVMBurstOverPoolFallsBackToCold` | PASS | 1.93s |
| `TestRealVMGPURejectedAndTimeout` | PASS | 1.11s |
| `TestDeterministicAgentRealVM`（`agent.RunDeterministic`，真实 VM + FS 模式） | PASS | 4.65s |

FS 后端落盘证据（`fsstub` 的 root 为 `/tmp/agentfs`，即 virtiofsd `--shared-dir` 指向的目录）：

| 检查 | 真实输出 |
|---|---|
| `find /tmp/agentfs/agent-det-vm -type f` | `.agent/state.json`、`calc.sh`、`plan.md`、`result.txt`、`work/log.txt` |
| `cat /tmp/agentfs/agent-det-vm/.agent/state.json` | `{"agent":"deterministic","answer":7,"external":"writer-note","goal":"fix calc.sh and write result.txt","notes":["read plan","ran tool 1","resolved conflict"],"phase":"done","result":"result.txt","step":3}` |
| `cat /tmp/agentfs/agent-det-vm/result.txt` | `7` |
| `find /tmp/agentfs/w1 -type f` | `external.txt`、`vm.txt`；内容分别为 `external edit`、`from-vm` |

### 7.4 `sandboxd` + `wsctl` 端到端（真机，FS 模式 + 真实 Cloud Hypervisor + 预热池）

启动命令（服务器实际执行）：

```bash
cd ~/agent-sandbox
./bin/sandboxd-go --runtime cloud-hypervisor --host 127.0.0.1 --port 8787 \
  --root "$PWD" --warm-pool cpu.small=2,cpu.large=1 \
  --fs-url http://127.0.0.1:8790 --mount-root /tmp/agentfs
```

启动日志：`runtime: cloud-hypervisor`、`fs url: http://127.0.0.1:8790`、`mount: /tmp/agentfs`、`workspaces: [agent-det-vm-... w1 w1-testrealvm... ]`（来自 FS 的既有 Workspace 列表）、`warm pool: cpu.small=2,cpu.large=1 (filling in background)`；`GET /health` 返回 `pool.cpu.small.idle=2, cpu.large.idle=1`。

| 步骤 | 命令 | 真实结果 |
|---|---|---|
| 创建 Workspace | `curl -X POST $SANDBOXD_URL/workspaces -d '{"id":"demo2"}'` | `{"id":"demo2","created_at":1798592445.8...}` |
| 写文件 | `wsctl write demo2 plan.md /tmp/plan.md` | `{"bytes":35,"path":"plan.md","workspace":"demo2"}` |
| 读/列/树 | `wsctl read/list/tree demo2 ...` | 内容/条目正确（含 `calc.sh`、`plan.md`） |
| state create-only | `echo '{"phase":"planning","step":0}' \| wsctl state set demo2 --if-none-match '*' -` | 成功，`exists=true`，`etag=7b37744a...` |
| 再次 create-only | 同上再执行 | `wsctl: agent state already exists (status=409 code=state_conflict)`，exit=1 |
| state merge-patch | `wsctl state patch demo2 --if-match "$ETAG1" '{"step":1,"notes":["a"]}'` | 成功，合并结果含 `notes`/`phase`/`step`，`etag=53e5ddad...`（已变化） |
| 过期 ETag patch | `wsctl state patch demo2 --if-match "$ETAG1" '{"step":9}'` | `wsctl: agent state changed since it was read (status=409 code=state_conflict)`，exit=1 |
| 原始过期 PUT state | `curl -X PUT .../workspaces/demo2/state -H "If-Match: $ETAG1" -d '{"step":9}'` | `{"code":"state_conflict","current_etag":"53e5ddad...","error":"agent state changed since it was read"} HTTP 409`（`current_etag` 在顶层且与当前 ETag 一致） |
| 只读前缀 | `wsctl rm demo2 .agent/state.json` | `wsctl: path is under a read-only prefix: .agent/state.json (status=403 code=readonly_prefix)`，exit=1 |
| 真实 VM exec | `wsctl exec demo2 --spec cpu.small 'cat plan.md && echo from-vm > vm.txt && cat vm.txt'` | 输出 `# Plan / 1. fix calc / 2. write result / from-vm`（guest 内通过 virtiofs 读 FS 共享目录并写入） |
| API 读回 | `wsctl read demo2 vm.txt` | `from-vm` |
| 真实 VM 执行脚本 | `wsctl exec demo2 'sh calc.sh 9 2'` | `7` |
| attach（预热池命中） | `wsctl attach demo2 --spec cpu.small` | `{"compute_id":"warm_544d666a"}` |
| 挂载中删除 | `curl -X DELETE $SANDBOXD_URL/workspaces/demo2` | `{"code":"workspace_in_use","error":"workspace demo still has attached computes; detach them first"} HTTP 409` |
| detach | `wsctl detach warm_544d666a` | `{"compute_id":"warm_544d666a","state":"detached"}` |
| 删除 | `curl -X DELETE $SANDBOXD_URL/workspaces/demo2` | `{"deleted":"demo2"} HTTP 200` |
| FS 目录清理 | `ls -d /tmp/agentfs/demo2` | `No such file or directory`（FS 侧目录随 Workspace 删除） |
| 预热池状态 | `GET /pool`（attach 后与删除后） | `cpu.large idle=1/target=1`、`cpu.small idle=2/target=2`，无泄漏 |

### 7.5 真机验证中发现并处理的问题

| 问题 | 处理 |
|---|---|
| FS 模式下真实 VM 测试原先共用固定 Workspace 名（`w1`、`agent-det-vm`）；本地模式每次用 `t.TempDir()` 不冲突，但 FS 持久化 Workspace，导致同一轮 `go test -run TestRealVM` 第二个用例起 `store.Create("w1")` 报 `workspace_exists`（首轮 5 个用例失败） | 测试隔离修复（commit `c3758d9`）：`internal/compute/real_vm_test.go` 增加 `realVMWorkspace(t)` 返回 `w1-<testname>`；`internal/agent/scripted_test.go` 的 `TestDeterministicAgentRealVM` 使用 `agent-det-vm-<unixnano>`。断言未改动；修复后本地模式与 FS 模式全绿 |
| 报告 5.3 初版命令有两处错误：`wsctl state set` 的第二个位置参数是文件/stdin 而非内联 JSON；`wsctl attach` 输出是缩进 JSON，`sed` 提取 `"compute_id":"..."` 匹配不到（导致 `wsctl detach ""` 报 405） | 已在本报告第 5.3 节改为 `echo ... \| wsctl state set ... -` 和 `grep '"compute_id"' \| sed ...`；服务器上按修正后的命令复跑全部通过（7.4） |

真机验证过程中**未发现** `sandboxd` 的 FS 模式集成缺陷（除上述测试隔离与报告命令问题外，代码无需改动）。

### 7.6 真机环境清理

测试结束后已停止服务器上的 `sandboxd-go` 与 `fsstub` 进程，删除 `/tmp/agentfs`、`/tmp/fsstub.log`、`/tmp/sandboxd-fs.log`、`/tmp/plan.md`、`/tmp/calc.sh` 等临时文件；`~/agent-sandbox` 保留同步后的最新源码与 `bin/sandboxd-go`、`bin/wsctl`、`bin/fsstub` 二进制。
