# 隐式不变量：证明、反例与属性测试

本文记录 `sandboxd`（Go 控制面）里隐含的不变量。每条给出形式化陈述、证明思路或反例、以及对应的属性测试。属性测试固定 seed（默认 `1`），可用 `PROP_SEED=<n> go test ./...` 探索其他输入。

## I1. Workspace 路径包含性

**陈述**：对任意 workspace `ws` 和相对路径 `rel`，若 `resolve(ws, rel)` 返回路径 `p`，则 `p` 的真实路径位于 `realpath(ws.Path)` 之内（等于或为其子路径）；`Write`/`Read`/`ListFiles` 只会触碰该范围内的文件。

**证明**：
1. 去掉 `rel` 开头的一个 `/`，做 `path.Clean`；若结果为 `..` 或以 `../` 开头直接拒绝（400）。
2. 取 `base = EvalSymlinks(ws.Path)`，`target = Join(base, FromSlash(clean))`。
3. 从 `target` 开始逐级向上找**最长的已存在前缀** `cur`，用 `EvalSymlinks(cur)` 解析；若解析结果不在 `base` 内则拒绝。剩余的 `suffix` 组件在 `EvalSymlinks` 时均不存在，因此它们不可能是 symlink；把它们拼回已解析前缀后再次检查包含性。
4. 若一路到根都不存在，则回退检查 `target` 是否在 `base` 内。

**发现的反例（已修复）**：旧实现只检查 `target` 或 `filepath.Dir(target)` 的 `EvalSymlinks`。若 workspace 内有 `link -> /outside`，而请求路径是 `link/newdir/file`（`newdir` 尚不存在），`EvalSymlinks(target)` 和 `EvalSymlinks(parent)` 都会失败，于是直接返回未解析的 `target`；随后 `Write` 的 `MkdirAll` 跟随 `link` 在 `/outside` 下创建目录并写入文件。修复为“最长已存在前缀”解析后，该路径在 `link` 处被解析到 `/outside` 并拒绝。

**测试**：`internal/workspace/properties_test.go` 的 `TestPropertyResolvedPathsStayInsideWorkspace`、`TestPropertySymlinkEscapeRejected`（包含 `link/file.txt`、`link/newdir/file.txt`、`link/a/b/c.txt`）。

## I2. Clone 不泄漏外部数据

**陈述**：`Clone(src, dst)` 后，`dst` 中的文件内容只来自 `src` 内的普通文件；`src` 中的 symlink 不得把外部文件内容复制进 `dst`。

**证明**：`copyDir` 只递归 `DirEntry.IsDir()`（symlink 的 `IsDir()` 为 false），并且只复制 `DirEntry.Type().IsRegular()` 的条目；symlink 和其他特殊文件被跳过。

**发现的反例（已修复）**：旧 `copyDir` 对非目录条目直接 `os.ReadFile`，会跟随 symlink 读取外部文件（如 `leak.txt -> /outside/secret`）并写入 clone。修复为只复制 regular 文件。

**测试**：`TestPropertyCloneDoesNotCopySymlinkTargets`。

## I3. 并发写原子性

**陈述**：对同一路径并发执行任意多个 `Write`，每个 `Read` 看到的要么是旧内容，要么是某次 `Write` 的完整内容；所有写完成后，最终文件等于某一次写入的完整 payload；结束后不残留 `.tmp` 文件。

**证明**：每次写在同一父目录创建唯一临时文件，写入、`Sync`、`Close` 后 `os.Rename` 到目标。同一文件系统内 `rename(2)` 原子替换目录项；读者打开的是旧 inode 或新 inode，不会看到半写内容。失败路径由 `defer` 删除临时文件；成功路径临时文件被 rename 掉。多个写者并发时最后一个 rename 获胜（last-writer-wins，合并语义不在沙箱层）。

**测试**：`TestPropertyConcurrentWritesAreAtomic`（2–8 个并发写者、随机 payload；校验最终内容属于 payload 集合且无 `.tmp`）。

## I4. 多写者 / 无独占租约

**陈述**：同一 Workspace 可同时被多台 Compute 挂载，API 面也可并发读写；不存在因“已被占用”而拒绝写的路径。

**证明**：`Store` 不保存 lease 状态；`Write` 只做每请求独立的临时文件 + rename；Compute 侧通过 virtiofs 共享同一目录。冲突合并属于 Workspace/文件系统层，不在沙箱实现。

**测试**：`TestMultiWriterNoExclusiveLease`（本地）、`TestRealVMMultiWriterAndConcurrentComputes`（真实 VM）。

## I5. 预热池槽位守恒

**陈述**：对每个 spec `s`，在任意可观察时刻：
`0 <= idle[s]`，`0 <= spawning[s]`，且 `idle[s] + spawning[s] <= target[s]`；`Acquire` 返回的 handle 互不重复。

**证明**：`loop` 只在 `idle+spawning < target` 时把 `spawning` 加一并启动 `spawnOne`，每次最多把和提高到 `target`。`spawnOne` 完成时先 `spawning--`，若未关闭且 `idle < target` 则加入 `idle`，否则销毁（`extra`）：因此和不会增加；`Acquire` 只减少 `idle`；`Close` 把 `closed` 置真并清空 `idle`，在途 `spawnOne` 完成后看到 `closed` 会销毁 handle。由此归纳可得上述不等式在状态转换下保持。ID 使用 `crypto/rand`，碰撞可忽略（旧实现的 `time.Now().UnixNano()` 混合位可能碰撞，已替换）。

**测试**：`TestPropertyWarmPoolSlotInvariants`、`TestWarmPoolSpawnErrorRetriesWithoutLeak`（注入启动失败，验证槽位不泄漏）。

## I6. 预热池关闭后无存活资源

**陈述**：`WarmPool.Close()` 返回后，池创建的所有 handle 都已 `Destroy`，没有遗留 goroutine。

**证明**：`Close` 在锁内置 `closed=true`，收集并清空 `idle` 与 `hot` 中的 handle，解锁后逐一销毁，然后 `wg.Wait()`。`loop` 由 `closed` 退出；`spawnOne` 与 `spawnHot` 均在 `wg` 中，且发布结果前检查 `closed`，若已关闭则销毁 handle。`spawnHot` 若在 `Close` 前已从 `idle` 取走 handle，`Close` 不会重复收集它，但 `finishHotSpawn` 看到 `closed` 会销毁它。

**测试**：`TestPropertyWarmPoolSlotInvariants`、`TestPropertyHotPoolBoundedAndDestroyed`（fake runtime 统计 live handle，`Close` 后必须为 0）。

## I7. 热视图缓存边界

**陈述**：对每个 `(spec, workspaceID, workspacePath)` key，`len(hot[key]) + hotSpawn[key] <= 1`；`len(hot) <= maxHot`（默认 8）；`Close` 后所有热视图 handle 被销毁。

**证明**：`EnsureHot` 仅在 `len(hot[key])+hotSpawn[key] == 0` 时递增 `hotSpawn` 并启动一个 `spawnHot`；`finishHotSpawn` 仅在 key 仍存在、未关闭且当前无条目时发布，否则销毁多余 handle，因此每个 key 至多一个 ready + 一个 in-flight 且总和不超 1。新 key 加入前若 `len(hot) >= maxHot` 会按 `hotOrder` 淘汰最旧 key（并销毁其 ready handle；在途 spawn 完成后发现 key 不存在会销毁）。`Close` 清空并销毁 `hot`，在途 spawn 由 `wg.Wait()` 等待并销毁。

**测试**：`TestPropertyHotPoolBoundedAndDestroyed`。

## I8. Compute ID 与 Handle 一致

**陈述**：`Compute.ID == Compute.Handle.ComputeID()`；`Attach` 成功返回的 compute 都有非空唯一 ID。

**发现的反例（已修复）**：旧实现对 warm pool 取出的 handle 仍生成新的 `cmp_...` 作为 `Compute.ID`，而 handle 内部 ID 是 `warm_...`，两者不一致（日志/run 目录与 API 返回 ID 对不上）。修复：`Attach` 在拿到 handle 后若 `handle.ComputeID()` 非空则采用它。

**测试**：`TestPropertyAttachComputeIDMatchesHandle`（包含热视图命中路径）。

## I9. 延迟非负

**陈述**：对任意 `t0, t1`，`msBetween(t0, t1) >= 0`；当 `t1 < t0`（时钟回拨）时为 0；否则等于 `round2((t1-t0)/ms)`。

**证明**：实现先计算 `d := t1.Sub(t0)`，若 `d < 0` 置 0，再换算并保留两位。

**历史 bug**：负 duration 曾直接返回负数；已修复。

**测试**：`TestPropertyMsBetweenIsNonNegative`（包含随机负 delta）。

## I10. HTTP pause/resume 动作映射

**陈述**：`POST /computes/{id}/pause` 返回 501 `not_implemented` 且错误信息包含 `'pause'`；`/resume` 对应 `'resume'`。

**历史 bug**：后缀判断长度写错，导致 `/pause` 与 `/resume` 映射错误；修复为 `strings.HasSuffix(r.URL.Path, "/resume")`。

**测试**：`TestPropertyPauseResumeActionMapping`（随机 compute id + 动作，校验状态码、code 与动作名）。

## I11. virtio-fs 热插拔端点

**陈述**：`AttachWorkspace` 只通过 `PUT /api/v1/vm.add-fs` 向 Cloud Hypervisor 添加 virtio-fs 设备，请求体为 `{"tag":"workspace","socket":<fs.sock>}`。

**历史 bug**：曾使用 `/vm.add-fs`，Cloud Hypervisor 返回 404；实际端点是 `/api/v1/vm.add-fs`。修复为常量 `addFSPath`。

**测试**：`TestPropertyAddFSEndpointAndPayload`（fake UDS HTTP server 只接受正确路径，并验证错误路径 `/vm.add-fs` 会失败）。

## I12. Cloud Hypervisor 启动参数

**陈述**：`StartIdle` 传给 Cloud Hypervisor 的参数包含：`--disk path=<rootfs>,image_type=raw`、`--memory size=<mem>M,shared=on`、`--vsock cid=<cid>,socket=<sock>`、`--api-socket path=<sock>`、`--serial file=<log>`、`--console off`、`--kernel`、`--initramfs`。

**历史 bug**：最初缺少 `image_type=raw`，Cloud Hypervisor 报 `Image type required for disk`；已修复。

**测试**：`TestPropertyCloudHypervisorArgs`。

## I13. Manager 关闭后无泄漏

**陈述**：`Manager.Close()` 返回后，所有 compute handle 和预热池 handle 都已销毁；与 `Attach` 并发时不会把新 handle 遗留在已关闭的 manager 外。

**证明**：`Attach` 在把 compute 写入 `m.computes` 时持有 `m.mu` 并检查 `m.closed`；若已关闭则销毁 handle 并返回 503。`Close` 在同一把锁下置 `closed=true`，随后销毁池和所有 compute handle。因此 `Attach` 要么在 `Close` 之前插入（随后被 `Close` 收集销毁），要么看到 `closed` 自行销毁。

## I14. 热视图不抢占突发容量

**陈述**：后台热视图准备只在 `len(idle[spec]) > 1` 时取走一台通用预热 VM，且仅当池 `target >= 3`；因此至少保留 1 台 idle 给即时请求，不会把 burst 的通用 warm hit 抢走。

**证明**：`spawnHot` 在锁内检查 `len(p.idle[key.spec]) > 1` 才 pop；`EnsureHot` 检查 `p.sizes[specName] >= 3`。池循环随后补充 idle。池 size=2 的 burst 测试保持 2 次 warm hit。

**测试**：`TestRealVMBurstOverPoolFallsBackToCold`、`TestPropertyHotPoolBoundedAndDestroyed`。

## 已知未解决 / 暂未形式化的边界

- **TOCTOU**：`resolve` 到实际 `open`/`rename` 之间，如果宿主机上有人并发替换 symlink，路径仍可能被重定向；当前假设 Workspace 宿主机目录由可信控制面管理。
- **崩溃持久性**：`Write` 做了文件 `fsync`，但没有 `fsync` 父目录；进程/机器崩溃可能丢失最后一次 rename 或留下 `.tmp`。
- **Workspace 删除与在途 Compute**：删除正在被 virtiofs 挂载的目录会让 VM 看到已删除目录；当前未阻止 `Delete`。
- **热视图失效**：删除 Workspace 后，已缓存的热视图要等淘汰或 `Close` 才销毁（数量有界）；尚未接入删除回调主动失效。
- **Exec 与 Detach 并发**：`ExecOn` 在释放锁后调用 handle，`Detach` 可能同时销毁 VM，导致在途 exec 返回 `worker_error`；接口未承诺“detach 等待在途 exec 完成”。
- **负 timeout**：HTTP 层未拒绝负数 timeout（会被当成立即超时）；属于输入校验缺口，不影响已证明的不变量。
