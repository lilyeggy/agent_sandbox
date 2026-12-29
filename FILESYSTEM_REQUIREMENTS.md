# 文件系统需求规格（存算分离 Agent Sandbox）

> 读者：文件系统/存储层实现方。
> 来源：沙箱控制面 `sandboxd` 当前实现（`internal/workspace`、`internal/httpapi`、`internal/runtime`）与 README/INVARIANTS 中已经验证过的语义。
> 目标：沙箱（Compute + 控制面）与文件系统并行实现，以本文作为两者之间的接口契约与验收依据。

需求级别：**MUST** = 不满足则沙箱无法正确工作；**SHOULD** = 强烈建议，缺失需在接口层补偿；**MAY** = 可选项。

---

## 1. 定位与边界

存算分离下，**文件系统（存储层）= 唯一事实来源**，Compute = 无状态、可丢弃、可随时换规格的临时执行体。

- 一个 **Workspace** 是 Agent 的全部持久状态，其内容是一棵**完整的目录树**（工作文件、脚本、产物、日志、`.agent/` 元数据），不是单个 `state.json`。
- Compute 本地的一切（内存、进程、`/tmp`、rootfs、`$HOME`）都是易失的，不要求持久化。
- 存储层**不感知** Compute、VM、预热池、调度、rootfs；只认 Workspace 与路径。
- Compute 侧**不解析**存储格式、不做镜像复制/export；通过挂载看到 Workspace 的实时视图。
- 文件系统**不解析** Agent 状态文档的业务 schema；它只提供文件 + 版本/条件写原语。`.agent/state.json` 是上层约定。

---

## 2. 功能需求

### FR-1 数据模型与路径

- **FR-1.1** Workspace 有稳定 ID 与独立生命周期（创建/删除/克隆/快照），不依赖任何 Compute 存在。
- **FR-1.2** 内容是任意目录树：嵌套目录、普通文件、二进制文件、隐藏文件/目录（含 `.agent/`）。路径以 `/` 分隔、相对 Workspace 根。
- **FR-1.3** 元数据至少包含：类型（file / dir / symlink）、size、mtime、权限位（至少可执行位）。通过 API 写入 MUST 能指定/保留权限；覆盖写 MUST NOT 无条件把可执行文件降级为不可执行（当前实现固定 0600，是缺陷）。
- **FR-1.4** 符号链接：MUST NOT 允许通过 symlink（含嵌套 symlink、指向尚不存在子路径的 symlink）读写 Workspace 之外的路径。该约束 MUST 由存储层/挂载层**独立强制**，不能只依赖控制面 API 校验。Clone/快照 MUST NOT 把外部 symlink 目标内容复制进来。
- **FR-1.5** 路径包含性规则与现有不变量 I1 一致：规范化后拒绝 `..` 逃逸、拒绝解析后落在 Workspace 根之外的路径；`/` 开头视作相对根。

### FR-2 双访问面（同一份数据）

- **FR-2.1 API 面**：不依赖 Compute 即可完整读写 Workspace（零 Compute 可用），供 Agent、CLI、控制面直接调用。
- **FR-2.2 挂载面**：可挂载进 Compute，在 guest 内呈现为 `/workspace` 的 POSIX 文件系统，看到整棵目录树（含 `.agent/`）。
- **FR-2.3 两面指向同一份数据**：实时一致，**不是**镜像或同步副本。API 写后 guest 新 open/read 立即可见；guest 写后 API 读立即可见。
- **FR-2.4** 挂载 MUST 支持**热插拔到已运行的 Compute**，不要求重启或重建 Compute。
- **FR-2.5 多写者、无独占租约**：同一 Workspace 可同时挂载到多台 Compute，API 也可同时读写；不得因"已被挂载/被占用"拒绝写。
- **FR-2.6** 挂载/卸载/Compute 销毁 MUST NOT 改变 Workspace 内容或持久性。

### FR-3 文件操作（API 面最小集合；挂载面由 POSIX 自然提供）

| 操作 | 要求 |
|---|---|
| Read | 整文件；**Range/offset 读**；大文件流式，不得要求调用方/控制面整文件进内存 |
| Write | 整文件覆盖，原子替换；可条件写（见 FR-4）；可指定权限位 |
| Append | 原子追加并返回写入 offset（用于 `.agent/journal.jsonl` 类日志） |
| Stat/Head | 返回类型、size、mtime、版本/ETag、权限 |
| List | 单层列目录，排序，**分页** |
| Tree | 递归列目录树，不跟随 symlink，**分页** |
| Mkdir | 显式创建目录 |
| Move/Rename | 原子；`overwrite` 语义；建议支持条件写 |
| Delete | 文件/目录；递归删除需显式 `recursive` 标志；拒绝删除 Workspace 根 |
| Copy | 文件/目录复制（可选，MAY） |
| Clone | 复制整个 Workspace 为新 Workspace（见 FR-5） |

通用要求：二进制透明；单文件大小上限与超限错误；操作失败不得留下半成品或对用户可见的临时文件。

### FR-4 并发、原子性与版本（CAS）

- **FR-4.1 单文件写原子性**：任意并发 `Write` 下，读者看到的要么是旧内容、要么是某次写入的完整内容；全部完成后文件等于某次完整 payload；不残留 `.tmp`。崩溃后不出现半写文件。
- **FR-4.2 多写者**：默认文件级 last-writer-wins 可接受；冲突合并不在 Compute 侧做。
- **FR-4.3 版本标识覆盖整棵树**：每个路径都有可比较的版本标识（ETag / version / generation，内容哈希或单调版本号均可）。**任何修改（包括挂载面内的写入）MUST 使版本变化**；读接口 MUST 返回它。
- **FR-4.4 条件写**：`PUT/DELETE/MOVE/PATCH` 支持 `If-Match` / `If-None-Match`（含 `*`），**在服务端原子校验**；不满足返回 `409` 及当前版本（`current_etag`）。这是整棵目录树的要求，不只 `state.json`。
- **FR-4.5 状态 PATCH 原子性**：JSON merge-patch 的读-合并-写 MUST 对并发写者原子（服务端 CAS 循环或服务端合并），不能只在控制面进程内加锁。
- **FR-4.6 跨面可检测**：guest 直接写 `.agent/state.json` 后，API 侧下一次条件写 MUST 检测到版本变化；建议进一步通过 FR-7.4 消除绕过。
- **FR-4.7 Workspace 级单调 sequence/generation**（SHOULD）：支持 `watch`/增量变更拉取，便于 Agent 感知外部修改。
- **FR-4.8 锁粒度**：路径/文件级；并发操作不得退化为 Workspace 级全局串行。
- **FR-4.9 持久性语义**：写确认后的持久性级别需明确并文档化（当前只 `fsync` 文件、未 `fsync` 父目录，建议补齐）。

### FR-5 快照、克隆、恢复

- **FR-5.1** Workspace 级快照：原子时间点视图，返回 `snapshot_id`；创建开销应接近 O(1)（CoW/reflink/内容寻址）。
- **FR-5.2** 支持从快照恢复、从快照克隆（分支）；克隆 MUST 保留目录结构、权限位、mtime，不泄漏 symlink 目标。
- **FR-5.3** 快照与并发写并发时，快照必须是某一时刻的一致视图；快照后的写入不影响快照。
- **FR-5.4** 删除 Workspace 时清理其全部快照与共享块（引用计数）。
- **FR-5.5** 关键文件（至少 `.agent/state.json`）应可回溯历史版本（通过快照或版本历史实现）。

### FR-6 生命周期

- **FR-6.1** Workspace 创建/查询/列表/删除/克隆独立于 Compute。
- **FR-6.2** 删除正在被挂载的 Workspace：MUST 定义明确行为（建议拒绝 `409` 或强制卸载后删除），不得让挂载中的 Compute 看到半删除目录。
- **FR-6.3** 存储服务重启后 Workspace 可恢复，已确认的写不丢失。
- **FR-6.4** 孤儿清理：残留临时文件、失效挂载句柄、过期热视图/快照引用。
- **FR-6.5** 删除不可恢复可以接受，快照提供恢复能力（MAY）。

### FR-7 挂载集成（与 Compute 的契约）

- **FR-7.1** 提供 `Attach(workspace, target) → mount_handle` 与 `Detach(mount_handle)`；目标可以是已运行的 Compute（热插拔）。
- **FR-7.2** 挂载实现自选（virtiofs/virtiofsd、FUSE、NFS、9p、CSI 等），但对 Compute 必须呈现 `/workspace` 下的 POSIX 语义：open/read/write/rename/unlink/mkdir/chmod/fsync，可执行脚本。
- **FR-7.3 挂载性能**：热挂载端到端（存储侧准备到 guest 可见）≤ 50ms 量级；已预挂载视图命中 ≈ 0.01ms；不得显著拖慢命令首输出（当前 ~35–40ms）。需返回拆分耗时（如 `virtiofsd_ms` / `hotplug_ms` / `mount_ms`）。
- **FR-7.4 `.agent/` 访问控制**（SHOULD）：挂载面将 `.agent/` 只读挂载，或提供受控的状态写通道（vsock/API），使 guest 不能绕过 CAS 直接改 `state.json`；文件 API 也不得无条件覆盖/删除 `.agent/state.json`。
- **FR-7.5 跨节点**（演进目标）：挂载 MUST NOT 要求 Compute 与存储在同一宿主机；可通过远端挂载或"快照拉取到本地缓存"实现。
- **FR-7.6** Workspace 删除或快照恢复时，应通知/失效已缓存的挂载视图。
- **FR-7.7** 挂载缓存策略必须保证 FR-2.3 的跨面可见性（至少 API 写后 guest 新 open/read 可见）。

### FR-8 状态文档约定（`.agent/state.json`）

- 路径固定 `.agent/state.json`，内容为 JSON 对象；文件系统视其为普通文件，不校验 schema。
- 控制面/Agent 通过状态 API 读写；文件系统提供 FR-4 的版本与原子 CAS 原语即可。
- 当前状态文档上限 8MB；大内容应放文件或追加日志，`state.json` 保持小（由上层约定，非文件系统强制）。

---

## 3. 非功能需求

| 编号 | 类别 | 要求 |
|---|---|---|
| NFR-1 | 一致性 | 跨面 read-your-writes；单文件原子；写确认后立即可见；版本变化可被条件写检测 |
| NFR-2 | 性能 | API 面小文件读写毫秒级、零 Compute 可用；挂载面读写接近本地文件系统；attach 不成为瓶颈；大目录 list/tree 分页；不因单 Workspace 并发全局阻塞 |
| NFR-3 | 安全隔离 | Workspace 为硬边界：API 与挂载面（含 symlink、硬链接、设备节点、挂载内 rename/delete）均不能越界访问其他 Workspace 或宿主机路径；per-Workspace 凭证/租户（Workspace ID 不应是唯一凭据）；跨节点传输需认证 |
| NFR-4 | 配额 | 单 Workspace 文件数、总字节数、单文件大小上限；超限返回明确错误码 |
| NFR-5 | 可观测 | 每 Workspace 操作计数、延迟、错误、容量；指标可按 `workspace_id` 与 sandboxd 关联；写操作审计（谁、何时、哪个路径/版本） |
| NFR-6 | 可运维/可替换 | 存储接口抽象，后端可从本地目录替换为远端/分布式/对象存储；可独立部署与扩缩容，不绑定控制面进程内实现 |
| NFR-7 | 兼容 | 保持当前 HTTP API 语义（或提供等价适配层）；现有确定性 Agent 流程（`internal/agent/scripted.go`）与属性测试应可原样通过 |

---

## 4. 接口契约（建议）

### 4.1 存储 API（控制面/Agent 调用）

```
CreateWorkspace(id?) -> Workspace
GetWorkspace(id) / ListWorkspaces() / DeleteWorkspace(id)
CloneWorkspace(id, newID?, fromSnapshot?) -> Workspace
SnapshotWorkspace(id) -> snapshot_id
RestoreWorkspace(id, snapshot_id)
Read(id, path, offset?, length?) -> bytes, meta(version, etag, size, mtime, mode)
Write(id, path, bytes, mode?, ifMatch? | ifNoneMatch?) -> meta(version, etag)
Append(id, path, bytes) -> offset, meta(version, etag)
PatchJSON(id, path, mergePatch, ifMatch?) -> meta(version, etag)   // 原子 CAS
Stat(id, path) -> meta
List(id, path, cursor?, limit?) -> entries, nextCursor
Tree(id, path, cursor?, limit?) -> entries, nextCursor
Mkdir(id, path, mode?)
Move(id, from, to, overwrite?, ifMatch?)
Delete(id, path, recursive?, ifMatch?)
Copy(id, from, to, overwrite?)            // MAY
```

### 4.2 挂载接口

```
Attach(workspace_id, compute_target) -> mount_handle, attach_breakdown{...}
Detach(mount_handle)
// 挂载点：/workspace；.agent/ 可选只读
```

### 4.3 版本与 ETag 规则

- 版本标识 MUST 稳定、可比、在任意字节变化后改变；跨 API 面与挂载面使用同一套标识。
- 条件写语义遵循 HTTP `If-Match` / `If-None-Match`（含弱比较前缀与 `*` 的现有处理）。
- 冲突错误统一：`409` + `code=state_conflict|version_conflict` + `current_etag`/`current_version`。

### 4.4 错误模型（机器可读 `code`）

`not_found`、`exists`、`bad_path`、`bad_request`、`conflict/version_conflict`、`not_empty`、`quota_exceeded`、`too_large`、`permission_denied`、`unsupported`、`internal_error`。错误体保持 `{error, code, ...details}`。

---

## 5. 职责划分

| 能力 | 归属 |
|---|---|
| Workspace 目录树、文件读写、原子写、路径包含性、symlink 防逃逸、tree/list/move/delete、clone | **文件系统** |
| 版本/ETag、条件写（CAS）、追加、Range、分页、权限位、配额 | **文件系统** |
| 快照、CoW 克隆、恢复、引用计数 | **文件系统** |
| 挂载/热插拔、跨节点挂载、挂载面隔离、`.agent` 只读挂载 | **文件系统** |
| `.agent/state.json` 约定、字段语义、merge-patch 的业务含义 | 控制面 / Agent（文件系统只提供 CAS 原语；若服务端 patch 则文件系统实现原子合并） |
| Compute/VM 生命周期、预热池、热视图缓存、rootfs、内存快照 | 沙箱控制面 / Compute |
| 鉴权凭证签发、租户与配额策略 | 控制面 + 文件系统共同（文件系统强制校验） |
| 指标采集与聚合、控制面元数据持久化 | 控制面（文件系统暴露自身指标） |

---

## 6. 现状映射与缺口（沙箱侧当前实现）

| 需求 | 现状 | 缺口 |
|---|---|---|
| 双面同一目录 | 满足：本机 virtiofsd `--shared-dir` 挂到 `/workspace` | 物理上要求 Compute 与存储同机 |
| 零 Compute 访问 | 满足：HTTP 文件/状态 API + `wsctl` | — |
| 多写者无租约 | 满足（I4） | — |
| 单文件原子写 | 满足（临时文件 + rename，I3） | 未 `fsync` 父目录；API 写固定 0600 丢执行位 |
| 路径包含性 | API 面满足（I1，最长已存在前缀解析） | 挂载面未由存储层独立强制；已知 TOCTOU |
| ETag CAS / PATCH | 仅 `.agent/state.json`，仅 API 面，进程内锁 | 文件 API 可绕过（`PUT/DELETE /files?path=.agent/state.json`）；guest 写绕过；整棵树无版本 |
| 追加 / Range / 流式 / 分页 / 大小限制 | 无（整文件进出内存） | 全部缺失 |
| 权限保留 | 无（API 写 0600，clone 0644） | 缺失 |
| 快照 / CoW | 无（clone 全量复制、丢权限 mtime、跳过 symlink） | 缺失 |
| 删除挂载中的 Workspace | 未阻止、未定义 | 需定义 |
| 重启恢复 | Workspace 目录可扫描恢复；Compute 元数据在内存 | 控制面注册表需持久化/reconcile |
| 鉴权 / 配额 / 审计 | 无（默认 127.0.0.1） | 缺失 |
| `.agent/` 保护 | 无 | 缺失 |
| 跨节点 | 无 | 需存储服务化 + 远程挂载/缓存 |

---

## 7. 验收标准（属性测试，延续 INVARIANTS 风格）

1. 路径包含性：随机路径 + 嵌套/悬空 symlink，任何 API 操作不触碰 Workspace 外文件（I1 扩展至挂载面）。
2. Clone/快照不泄漏外部 symlink 目标内容，且保留权限位与 mtime。
3. 并发写原子性：读者只见旧/新完整内容，无 `.tmp` 残留（I3）。
4. 多写者无独占租约：挂载中 + API 并发写均不被拒绝（I4）。
5. 条件写冲突：过期 ETag 返回 409 + 当前版本；`If-None-Match: *` 仅首次成功。
6. 跨面检测：guest 写 `state.json` 后 API 条件写失败；API 写后 guest 读到新内容。
7. PATCH 并发原子性：多个并发 PATCH 不丢更新（或冲突），结果可线性化。
8. 快照原子性：快照后继续写，快照内容不变；从快照恢复/克隆得到一致视图。
9. 删除挂载中 Workspace：按定义行为执行（拒绝或先卸载），无半删除视图。
10. 配额/大小上限：超限返回约定错误码且不产生部分写入。
11. 重启恢复：已确认写在存储服务重启后可读。
12. 挂载/卸载/Compute 销毁后 Workspace 内容与版本不变。

---

## 8. 非目标

- VM 生命周期、预热池、调度、rootfs/镜像管理、v2 内存快照（pause/resume）——属于计算侧。
- 解析或校验 Agent 状态文档的业务字段（`phase`、`step` 等）——属于上层约定。
- 自动冲突合并（CRDT 等）——不作为 v1 要求；冲突显式暴露给调用方。
- Compute 本地状态（`/tmp`、rootfs、进程内存）持久化。

---

## 9. 分期建议

| 阶段 | 内容 |
|---|---|
| **P0（对齐现状 + 堵漏洞）** | 双面同数据、原子写、整棵树版本/条件写、挂载面独立隔离、`.agent/` 保护、删除挂载语义、权限保留、追加/Range/流式/分页/大小上限、最小鉴权 |
| **P1（状态树语义）** | 快照/CoW 克隆/恢复、追加日志、sequence/watch、配额与审计、重启恢复 |
| **P2（物理存算分离）** | 存储服务独立部署、后端可替换、跨节点挂载/本地缓存、多副本/高可用 |

---

## 附录 A：沙箱侧现状答复（给文件系统实现方的澄清）

### A.1 多 Agent / 多沙箱怎么共享文件

- **存储模型**：Workspace = 一棵**共享可变活树**，多写者、无独占租约。API 面与多台 Compute 可同时读写同一 Workspace（INVARIANTS I4；`TestRealVMMultiWriterAndConcurrentComputes` 中 `cpu.small` 与 `cpu.large` 两台 Compute 同时挂同一 Workspace，API 并发写）。
- **使用约定**：一个任务 / 一个 Agent 一个 Workspace；同一任务内换规格导致多个 Compute 实例、以及 Agent 的 API 客户端并发写，是常态。
- **没有分支/合并**：`clone` 是全量复制（跳过 symlink、丢权限与 mtime），无 diff/merge，README 标注为占位。
- **结论**：FS 底层以「每 Workspace 一棵活树 + 多写者 + 版本/条件写」为主；分支与交付用「快照 + 克隆」实现（P1）；合并逻辑不进 FS v1，留在上层。

### A.2 运行形态与部署拓扑

- **隔离**：Cloud Hypervisor v55 microVM（KVM）+ virtiofsd 1.10 + vsock guest agent；每 VM 一份 rootfs 拷贝（256MB ext4，~60ms）；Ubuntu 5.15 内核 + 自建 initramfs + Alpine guest。`LocalRuntime` 仅本地测试用（普通子进程，不是沙箱）。
- **拓扑**：**当前是单机**。`sandboxd` 默认 `127.0.0.1:8787`；Workspace 在 `data/workspaces/<id>` 本机目录；virtiofsd `--shared-dir` 指本机路径；Cloud Hypervisor API 与 vsock 都是 unix socket。无跨节点调度，Compute 元数据在内存。
- **结论**：今天 MUST 支持同机（virtiofs 本地路径）；但不要把"永远同机"写死——P2 目标是存储服务独立部署、跨节点挂载或快照拉取到本地缓存。跨机时 FR-2.3 的可见性模型需单独定义。

### A.3 热插挂载是不是硬性刚需

- **每次 `/exec` 都是一次 attach → exec → detach**。预热池里的空闲 VM 启动时**不挂任何 Workspace**（`StartIdle`）；attach 时才启动 virtiofsd、`PUT /api/v1/vm.add-fs` 热插拔、guest 内 `mount -t virtiofs workspace /workspace`。即"空沙箱起跑、attach 时才挂"是默认路径，热插拔是**共享预热池**（VM 与 Workspace 解耦）的前提；去掉它只能 per-workspace 预绑定 VM。
- **热视图缓存**：仅当池 target ≥ 3 且有富余 idle VM 时，后台取一台调 `AttachWorkspace` 预挂特定 `(spec, workspace)`；最多缓存 8 个 key、每 key 1 台；命中时 `AcquireHot` 只是查表（0.01ms）；取走后后台补一台。不是所有任务都预挂，只有最近 attach 过的 Workspace 且后台预挂完成才有。
- **不需要挂载的场景**：只做 API 操作（读文件、改状态、列目录、写文件）不需要 Compute、不需要挂载。确定性 Agent 流程即先纯 API 定位，再一次性 exec。
- **结论**：挂载 MUST 支持热插拔到已运行 Compute（FR-2.4 / FR-7.1 保留）；0.01ms 是控制面缓存优化，不要求 FS 提供；FS 需提供 `Attach/Detach` 及耗时拆分。

### A.4 `.agent/` 里有什么、谁在读写

- **现状**：代码里只有 `.agent/state.json`；`journal.jsonl` 是建议项，尚未实现。
- **state.json 读写方**：
  - 控制面 / Agent 通过 HTTP `/state`（GET/PUT/PATCH）读写：ETag CAS、merge-patch、8MB 上限。
  - guest 内可读：`scripted.go` 在 guest 里 `grep`/`cat .agent/state.json`。
  - guest 内**技术上可直接写**：README 明确承认会改变 ETag、API 下次条件写能发现，但绕过 CAS；无测试依赖此行为。
  - 文件 API 也可经 `/files?path=.agent/state.json` 写/删（当前实现漏洞）。
  - 实际流程：真实 Agent 用 `wsctl`（API）写状态，`exec` 只跑命令。
- **建议**：`state.json` 由控制面/Agent 写、guest 只读；`journal.jsonl` 由产生事件的一方（guest/Compute 侧执行事件或控制面决策）追加，FS 只提供原子追加。因此 `.agent` 不应只是"普通文件靠约定"：需 FS/挂载层强制（`.agent` 只读挂载或受控写通道）。

### A.5 沙箱侧缓存/快照/本地目录机制的去留（FS 服务化后）

| 机制 | 现状实现 | FS 服务化后 |
|---|---|---|
| 通用预热池 | 按 spec 预启动空闲 VM，不挂 Workspace | **保留**（与 FS 无关） |
| 热视图缓存 | 按 `(spec, workspaceID, workspacePath)` 预挂载，≤8 个，target≥3，只用富余 idle VM | **保留概念**：`Attach` 改为调 FS 挂载；key 去掉本地路径；需新增失效机制（删除/快照恢复） |
| 每 VM rootfs 拷贝 | 256MB ext4 拷贝 ~60ms | **保留**（计算侧） |
| 快照/恢复 | 无（pause/resume 返回 501） | 计算侧内存快照仍属 v2；FS 侧快照/CoW 为新增能力 |
| Workspace 本地目录 | `Store` 直接 `os.*` 操作 `data/workspaces/<id>`；启动扫描目录恢复；`ws.Path` 传给 virtiofsd；`hotKey` 含 path；clone 用 `copyDir` | **废弃**，改为 FS 客户端；Workspace 标识改用 FS 的 ID/版本 |
| 挂载实现 | virtiofsd `--shared-dir` 本机路径 + add-fs 热插拔 + guest mount | **保留 virtiofs 作为同机快速路径**；远程后端替换为挂载适配层（host FUSE/NFS 再导出，或 FS 自带传输/快照本地缓存） |
| 控制面元数据 | Compute 注册表在内存，重启丢失 | 仍需沙箱侧持久化/reconcile（不属于 FS） |
