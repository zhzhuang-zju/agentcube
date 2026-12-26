# Kata + Cloud Hypervisor 单容器 MicroVM PoC 记录

## 新版 sandbox-proxy：每槽位独立 netns（2026-12-24）

下文原 Bridge + TAP 操作仅作历史记录。**新版不要再运行旧的 `init-net.sh`**。先部署 [sandbox-proxy](../../sandbox-proxy/sandbox-proxy/sandbox-proxy.yaml)，由 `sandbox-net-init` 创建四个槽位。它保留已有状态文件，升级前需排空旧沙箱，确认旧数据不再使用后再移除旧格式文件并重启初始化容器。

- 管理器 DaemonSet 使用 `hostNetwork: true`、`dnsPolicy: ClusterFirstWithHostNet`，UID/GID `10001:10001`，与代理的 manager UID/GID 一致。节点需为该受信任的管理器提供 containerd socket 访问以及静态清单、DAN 和网络状态目录写权限。网络状态目录必须整体挂载，不能只挂载文件。确保 API 和探针端口在主机网络上无冲突，并限制管理 API 的访问来源。
- Kata `runtime-rs` 4.4.0 会先在 shim 所在的命名空间查找 TAP，随后才使用 DAN 的 `netns`。在每台节点上将 [启动器](../../hack/containerd-shim-agentcube-v2) 安装为 `/usr/local/bin/containerd-shim-agentcube-v2`（root 所有、0755，需在 containerd 的 PATH 中），管理器添加 `--kata-runtime=io.containerd.agentcube.v2`。启动器依赖 `/usr/bin/nsenter`、现有 `/usr/local/bin/containerd-shim-kata-v2` 及默认 DAN 目录 `/run/kata-containers/dans`。无需替换原 Kata shim。
- 管理器的 `--vm-ip=10.0.0.2`、`--vm-gateway-ip=10.0.0.1`、`--tap-name=tap` 和 `--health-check-port=49983` 必须与初始化脚本一致。宿主机通过 `veth_ip` 探测，不直连复用的 Guest IP。`sandbox-manager` 是初始化完成后的唯一状态写入者。
- `free → creating → running → free`：健康检查通过后才发布代理路由。创建 API 仍返回 `ready`。实测 `ac-net-test` 位于 `netns-0`，通过代理 10443 转发至 `49983/health` 返回 204，`6633/` 返回 200；删除后槽位恢复，TAP 保留。

## 1. PoC 目标

在不创建 Kubernetes Pod（绕过 API Server / kubelet Pod 链路）的前提下，验证节点侧直接通过 `containerd`（独立 namespace）+ `Kata Containers` + `Cloud Hypervisor` 拉起、接入独立网络（预建 TAP 池 + Kata DAN）、执行命令并清理**单容器 MicroVM 沙箱**的完整链路。

## 2. 实验环境

宿主机为无 `/dev/kvm` 的 Linux `amd64` 开发机，采用**两层虚拟化**方式做功能验证（参考 `cluster-lab.md` 的 QEMU TCG 方案）：

- **外层实验节点：** `qemu-system-aarch64`（`-machine virt,virtualization=on,gic-version=3 -cpu cortex-a72 -accel tcg,thread=multi -smp 4 -m 4096`）启动 Debian 13 generic ARM64 cloud image（内核 `6.12.121+deb13-arm64`），节点内成功暴露 `/dev/kvm`。
- **节点运行时：**
  - `containerd 1.7.24`（Debian 13 仓库安装）
  - `Kata Containers 4.4.0` ARM64 静态包（`kata-static-4.4.0-arm64.tar.zst`，Rust 版 `runtime-rs` shim）
  - `cloud-hypervisor v54.1` + `virtiofsd` + Guest Kernel `6.18.62` + `kata-containers.img`（`erofs`）

> 注：外层为跨架构 QEMU TCG 纯软件模拟，仅用于功能验证，启动耗时不代表物理机 KVM 性能。

## 3. 关键配置

1. 将 `/opt/kata/runtime-rs/bin/containerd-shim-kata-v2` 软链到 `/usr/local/bin/containerd-shim-kata-v2`。
2. 创建 `/opt/kata/share/defaults/kata-containers/runtime-rs/configuration-clh-runtime-rs.toml`：
   - `[runtime]` 中设置 `name = "virt_container"`、`hypervisor_name = "clh"`、`agent_name = "kata"`、`static_sandbox_resource_mgmt = true`、`sandbox_cgroup_only = true`。
   - `[hypervisor.clh]` 中设置 `path = "/opt/kata/bin/cloud-hypervisor"`、`kernel = "/opt/kata/share/kata-containers/vmlinux.container"`、`image = "/opt/kata/share/kata-containers/kata-containers.img"`、`rootfs_type = "erofs"`、`shared_fs = "virtio-fs"`。
   - **踩坑记录：** `runtime-rs` 不接受 `virtio-blk`，`vm_rootfs_driver` 与 `block_device_driver` 必须配置为 **`virtio-blk-pci`**（否则报 `virtio-blk is unsupported block device type`）。
   - 静态资源底座配置：`overhead_vcpus = 0.0`、`overhead_memory = 128`（MiB）。
   - TCG 环境下 Guest 启动较慢，将 `[agent.kata]` 的 `reconnect_timeout_ms` 调大到 `60000`、`create_container_timeout` 调大到 `120`。

## 4. 验证结果

在独立 containerd namespace `agentcube` 下（与 kubelet 的 `k8s.io` 隔离），不传 `io.kubernetes.cri.container-type` annotation（Kata 自动按 `SingleContainer` 模式启动，无 pause 容器）：

| 验证项 | 命令 / 操作 | 实测结果 |
| --- | --- | --- |
| **拉起单容器 MicroVM** | `ctr -n agentcube run --rm --runtime io.containerd.kata.v2 --runtime-config-path .../configuration-clh-runtime-rs.toml --cpus 1 --memory-limit 536870912 docker.io/library/alpine:latest kata-clh-poc sh -c "uname -a; nproc; free -m"` | 成功。Guest 内核为 **`6.18.62`**（宿主机为 `6.12.121+deb13-arm64`），`nproc = 1`，可用总内存 **`606 MiB`**（`512 MiB` 业务 + `128 MiB` `overhead_memory` = `640 MiB` 扣除内核保留）。 |
| **后台常驻与进程树** | `ctr -n agentcube run -d ... sb-poc-1 sleep 300` | 成功。`ctr -n agentcube tasks ls` 显示 `RUNNING`；宿主机进程树为 1 个 `containerd-shim-kata-v2` + `virtiofsd` + 1 个 `cloud-hypervisor`（无 pause 容器）。 |
| **运行中 Exec** | `ctr -n agentcube tasks exec --exec-id e1 sb-poc-1 sh -c "uname -r && nproc"` | 成功返回 `6.18.62` 和 `1`。 |
| **销毁与清理** | `tasks kill -s SIGKILL` → `tasks rm` → `containers rm` | 成功。`containerd-shim-kata-v2`、`virtiofsd`、`cloud-hypervisor` 全部干净退出，无残留进程，对应的 cgroup 子目录也被自动删除。 |
| **Cgroup 落位检查** | 启动时传 `--cgroup /agentcube-sandboxes.slice/sb-poc-3`，读取该 cgroup 的 `cgroup.procs` 与 `memory.current` | **成功。** `containerd-shim-kata-v2`、`virtiofsd` 和 `cloud-hypervisor` **全部落入** `0::/agentcube-sandboxes.slice/sb-poc-3`（与 `kubepods.slice` 平级），`memory.current` 正常计账（实测 ~126 MiB），销毁后该子目录被自动清理。 |
| **网络接入（预建 TAP + Kata DAN）** | 用 `init-net.sh`（`TAP_COUNT=4`）创建 `sandbox-bridge`（`10.200.0.1/24`）及 `tap-0`~`tap-3`；在 `/run/kata-containers/dans/sb-net-poc.json` 写入 `host-tap`（`tap-0` / `10.200.0.10/24` / `02:42:ac:c8:00:0a`），以 `--net-host` 启动 `sb-net-poc` 并在 VM 内监听 `8080` | **成功。** VM 内 `eth0` 自动配好 `10.200.0.10/24` 与默认路由 `10.200.0.1`；VM 内 `ping 10.200.0.1` 0 丢包；宿主机 `ping 10.200.0.10` 0 丢包且 `curl http://10.200.0.10:8080/` 返回 `hello-from-microvm`；VM 内 `nc -zv 1.1.1.1 443` 外网出向连通；销毁后 `tap-0` 保留在网桥中可继续复用。 |

## 5. 全链路集成与验证（Placeholder Pod + sandbox-manager + sandbox-proxy + E2B）

在单容器 MicroVM PoC 跑通后，在同一台 ARM64 实验机（`kata-poc`）上继续部署了完整的控制面与数据面组件，验证了从 **E2B Python SDK** 到 **Kata MicroVM 内执行命令**的端到端闭环。

### 5.1 整体组件拓扑

```text
[宿主机 x86_64]
  e2b-sdk/*.py (e2b==2.45.1)
      │  SSH 隧道: -L 18081:127.0.0.1:18081
      ▼
[ARM64 实验机 kata-poc (10.0.2.15)]
  ├─ router (:18081) ──┬─ 控制面 ──▶ workload-manager (:18080, --enable-vm-pool)
  │                    │                 │  POST/DELETE http://10.0.2.15:30090/v1/sandboxes
  │                    │                 ▼
  │                    │             sandbox-manager (DaemonSet + NodePort :30090, externalTrafficPolicy=Local)
  │                    │                 ├── 占位 Static Pod (/etc/kubernetes/manifests/agentcube-placeholder.yaml)
  │                    │                 ├── 记账 & 剩余配额准入 (SandboxNode.status.allocatable / committedResources / nodeIP)
  │                    │                 ├── 读写 /var/lib/sandbox-pool/sandbox-net-state.json
  │                    │                 └── containerd (/run/containerd/containerd.sock, ns=agentcube)
  │                    │                         └── Kata runtime-rs + Cloud Hypervisor MicroVM (10.200.0.x, envd:49983)
  │                    │
  │                    └─ 数据面 (Host: 49983-<sandboxID>.localhost:18081)
  │                                      ▼
  │                              sandbox-proxy (DaemonSet, hostNetwork, :10443, 只读 /var/lib/sandbox-pool)
  │                                      └──▶ MicroVM (10.200.0.x:49983 / :6633)
  └─ K3s v1.37.3+k3s1 (独立 /run/k3s/containerd/containerd.sock)
       ├── sandbox-pool-controller (Deployment) -> SandboxPool/default -> SandboxNode/kata-poc
       ├── agentcube-redis (Pod, agentcube ns, 密码 e2e-pass)
       └── CodeInterpreter/e2b-vm-demo (default ns, sandboxPoolName: default)
```

### 5.2 各阶段实测结果

| 验证阶段 | 关键操作 | 实测结果 |
| --- | --- | --- |
| **1. K3s + 占位 Pod** | 安装单节点 K3s（开启 `--kubelet-arg=pod-manifest-path=/etc/kubernetes/manifests`），部署 `sandbox-pool-controller`、`sandbox-manager`，创建 `SandboxPool/default`（`1 CPU / 1Gi`，`minNodeResources: 500m / 512Mi`，`maxNodeShare: 50`） | `SandboxNode/kata-poc` 为 `Ready=True`（`PlaceholderAccounted`），Mirror Pod `agentcube-placeholder-kata-poc` 运行中，`status.nodeIP = 10.0.2.15`，K3s 节点已计账。 |
| **2. `sandbox-manager` API + 记账** | 通过 `NodePort :30090` 调用 `POST /v1/sandboxes`（含超额请求与额度内请求）及 `DELETE /v1/sandboxes/{id}` | 超额请求直接返回 `HTTP 409` 且不消耗 TAP；额度内请求自动分配空闲 TAP、拉起 MicroVM、探测 `:49983/health` 就绪后返回 `{"sandboxId","status":"ready","entrypoint":"10.0.2.15"}`；`SandboxNode.status.committedResources` 实时同步；删除后 MicroVM、DAN 文件、TAP 槽位与记账全部干净回收，重复删除返回 `404`。 |
| **3. `sandbox-proxy` 路由** | 导入 `sandbox-proxy/agentcube-sandbox-proxy-linux-arm64.tar`，部署 DaemonSet（`hostNetwork: true`，`:10443`，只读挂载 `/var/lib/sandbox-pool`） | 通过 `X-Sandbox-Id` + `X-Sandbox-Port` 请求 `http://10.0.2.15:10443/health` 返回 `204 No Content`，访问 `:6633` 返回 `200 OK`（`ok`）；不存在的沙箱被拒绝。 |
| **4. E2B 控制面 + 数据面全链路** | 基于 `feat/e2b-vmpool-integration` 分支编译 `workload-manager` & `router`，使用宿主机 `e2b==2.45.1` Python SDK（[e2b-sdk/](../../e2b-sdk/) 下 5 个脚本） | `create_and_get.py` → `list.py` → `connect.py` → `run_command.py`（执行 `uname -a && nproc && echo hello-from-e2b-sdk`，在 MicroVM 内核 `6.18.62 aarch64` 内返回 `exit_code: 0`）→ `delete.py` 全链路跑通；TTL 到期后 `workload-manager` GC 也能自动回收 MicroVM 和 TAP 槽位。 |

---

## 6. 复现与重启环境指南

### 6.1 从现有镜像快速恢复（推荐）

实验机磁盘镜像与密钥已保留在宿主机 `/root/kata-vm/` 目录中（`worker.qcow2`、`nvram.fd`、`cidata.iso`、`lab-key`、`kata-static-4.4.0-arm64.tar.zst`），可直接拉起：

#### 第 1 步：在宿主机启动 ARM64 实验机

```bash
cd /root/kata-vm
qemu-system-aarch64 \
  -machine virt,virtualization=on,gic-version=3 \
  -cpu cortex-a72 -accel tcg,thread=multi -smp 4 -m 4096 \
  -drive if=pflash,format=raw,readonly=on,file=/usr/share/AAVMF/AAVMF_CODE.fd \
  -drive if=pflash,format=raw,file=nvram.fd \
  -drive if=virtio,format=qcow2,file=worker.qcow2 \
  -drive if=virtio,format=raw,readonly=on,file=cidata.iso \
  -netdev user,id=n,hostfwd=tcp:127.0.0.1:22222-:22 \
  -device virtio-net-pci,netdev=n,romfile= \
  -display none -serial file:console.log -monitor none \
  -daemonize -pidfile qemu.pid
```

等待约 20~40 秒后 SSH 登录：

```bash
ssh -p 22222 -i /root/kata-vm/lab-key -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null debian@127.0.0.1
```

#### 第 2 步：在实验机内恢复重启易失项（网桥/TAP 与 E2B 进程）

`worker.qcow2` 中已持久化 K3s、`containerd`、Kata 配置、`envd-demo:6633-arm64`（含 `/bin/bash`）以及 K8s 内的 `sandbox-pool-controller`、`sandbox-manager`、`sandbox-proxy`、`agentcube-redis`、`SandboxPool`、`CodeInterpreter` 等全部对象。重启后只需恢复以下非持久化项：

1. **重建 `sandbox-bridge`、TAP 设备（`tap-0`~`tap-3`）、iptables NAT 规则与状态文件：**
   （在宿主机先将 `docs/proposals/placeholder-pod-proposal/init-net.sh` 拷入实验机，修改 `TAP_COUNT=4` 后执行）
   ```bash
   sudo bash /tmp/init-net.sh /var/lib/sandbox-pool/sandbox-net-state.json
   sudo mkdir -p /run/kata-containers/dans
   ```
   确认 K3s 核心 Pod 均为 `Running`：
   ```bash
   sudo k3s kubectl get pods -A
   sudo k3s kubectl get sandboxnodes
   ```

2. **启动 `workload-manager` 与 `router`（如 `/tmp/e2b-poc` 在重启后被清空，需从宿主机重新 `scp` 二进制）：**
   ```bash
   # 在宿主机交叉编译（feat/e2b-vmpool-integration 分支，需补上 router 的 /sandboxes 路由别名）
   # CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/workload-manager-e2b-arm64 ./cmd/workload-manager
   # CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/router-e2b-arm64 ./cmd/router

   # 在实验机内启动
   REDIS_IP=$(sudo k3s kubectl -n agentcube get pod agentcube-redis -o jsonpath='{.status.podIP}')

   nohup env KUBECONFIG=/etc/rancher/k3s/k3s.yaml \
     REDIS_ADDR="${REDIS_IP}:6379" \
     REDIS_PASSWORD="e2e-pass" \
     /tmp/e2b-poc/workload-manager-e2b-arm64 \
     --port=18080 \
     --enable-vm-pool \
     --sandbox-manager-node-port=30090 \
     --sandbox-proxy-port=10443 \
     --default-namespace=default \
     > /tmp/e2b-poc/workload-manager.log 2>&1 < /dev/null &

   nohup env REDIS_ADDR="${REDIS_IP}:6379" \
     REDIS_PASSWORD="e2e-pass" \
     WORKLOAD_MANAGER_URL="http://127.0.0.1:18080" \
     AGENTCUBE_NAMESPACE="default" \
     /tmp/e2b-poc/router-e2b-arm64 \
     --port=18081 \
     > /tmp/e2b-poc/router.log 2>&1 < /dev/null &
   ```

3. **在宿主机建立 SSH 端口转发并运行 E2B Python SDK 验证：**
   ```bash
   ssh -f -N -p 22222 -i /root/kata-vm/lab-key -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
     -o ServerAliveInterval=30 -L 18081:127.0.0.1:18081 debian@127.0.0.1

   # 创建并获取详情
   python3 e2b-sdk/create_and_get.py
   # 列出沙箱
   python3 e2b-sdk/list.py
   # 数据面执行命令
   python3 e2b-sdk/run_command.py <sandbox_id> "uname -a && nproc"
   # 删除沙箱
   python3 e2b-sdk/delete.py <sandbox_id>
   ```

4. **关闭实验机（释放宿主机 ~5 GiB 内存）：**
   ```bash
   pkill -f "18081:127.0.0.1:18081" || true
   ssh -p 22222 -i /root/kata-vm/lab-key debian@127.0.0.1 'sudo poweroff'
   ```

### 6.2 从零搭建关键步骤速查

若需在全新节点从零复现，按以下顺序执行即可：

1. **宿主机运行时**：安装 `containerd`（独立 `/run/containerd/containerd.sock`）与 Kata 4.4.0 静态包，配置 `configuration-clh-runtime-rs.toml`（`virtio-blk-pci`、`dan_conf = "/run/kata-containers/dans"`、`sandbox_cgroup_only = true`、`static_sandbox_resource_mgmt = true`），导入带 `/bin/bash` 和 `envd` 的镜像到 `ctr -n agentcube`。
2. **网络池初始化**：运行 [init-net.sh](placeholder-pod-proposal/init-net.sh) 生成 `sandbox-bridge`、`tap-*`、NAT 规则和 `/var/lib/sandbox-pool/sandbox-net-state.json`。
3. **K3s 集群**：安装 K3s（`--disable=traefik,servicelb,metrics-server,local-storage --write-kubeconfig-mode=644 --kubelet-arg=pod-manifest-path=/etc/kubernetes/manifests`），单节点测试时给节点打标 `placeholder=true` 并移除 `node-role.kubernetes.io/control-plane` 标签。
4. **CRD 安装**：使用 `kubectl apply --server-side` 安装 `manifests/charts/base/crds/`（4 个 AgentCube CRD）以及 `sigs.k8s.io/agent-sandbox@v1.0.12/k8s/crds/`（4 个 `agent-sandbox` CRD，确保 `workload-manager` cache 同步不超时退出）。
5. **部署组件**：
   - 导入并部署 `sandbox-pool-controller`、`sandbox-manager`（DaemonSet 挂载目录 `/var/lib/sandbox-pool`、`/etc/kubernetes/manifests`、`/run/containerd/containerd.sock`、`/run/kata-containers/dans` + NodePort `30090` `externalTrafficPolicy: Local`）；
   - 导入并部署 [sandbox-proxy.yaml](../../sandbox-proxy/sandbox-proxy.yaml)（`:10443`，只读挂载 `/var/lib/sandbox-pool`）；
   - 创建 `SandboxPool/default`、`CodeInterpreter/e2b-vm-demo`、`agentcube-redis`；
   - 启动 `workload-manager`（`--enable-vm-pool`）与 `router`（不开启 OIDC）。

---

## 7. 关键工程踩坑记录

1. **ARM64 Kata `runtime-rs` 缺少 CLH 配置 & 块设备驱动差异**：`kata-static-4.4.0-arm64.tar.zst` 未生成 `configuration-clh-runtime-rs.toml`，需手写且 `vm_rootfs_driver` / `block_device_driver` 必须填 `virtio-blk-pci`。
2. **Kata DAN（`host-tap`）生效前提**：容器 OCI Spec 中必须省略空 `network` namespace（`ctr --net-host` / Go SDK `oci.WithHostNamespace(specs.NetworkNamespace)`），否则 Kata 会建空 netns 并跳过 DAN 加载。
3. **containerd Go SDK 在非特权容器内创建容器**：使用 `oci.WithImageConfig(img)` 会触发客户端本地 `mount`（报 `operation not permitted`）；改为读取 `img.Spec()` 手动组装 `WithProcessArgs`/`WithEnv`/`WithProcessCwd` 即可免特权运行。
4. **单文件 `hostPath` 挂载遇到编辑器换 inode 脱离**：`sandbox-manager` 必须挂载整个目录 `/var/lib/sandbox-pool`（`DirectoryOrCreate`），不能挂载单个 `sandbox-net-state.json` 文件，否则宿主机侧编辑/替换文件后容器会继续写旧 inode。
5. **`sandbox-proxy` 非 root 监听端口**：Pod 以 UID `10002` + `hostNetwork: true` 运行，监听 `443` 会报 `permission denied`；改为监听 `10443` 即可免特权直接启动。
6. **官方 `e2b` Python SDK（`v2.45.1`）适配要点**：
   - 客户端本地强制校验 `api_key` 非空且匹配 `^e2b_[0-9a-f]+$`；
   - SDK 调用 `POST /sandboxes` 和 `POST /sandboxes/{id}/connect`，Router 需同时注册 `/sandboxes` 与 `/v2/sandboxes` 路由；
   - SDK `commands.run()` 在 `envd` 内固定通过 `/bin/bash -l -c` 执行，沙箱镜像内必须包含 `/bin/bash`；
   - 本地无域名泛解析时，数据面可通过 `sandbox_url="http://49983-<sandbox_id>.localhost:18081"`（利用系统自带 `*.localhost -> 127.0.0.1` 解析）直达 Router 数据面中间件；
   - QEMU TCG 下冷启动约 55~65s，创建请求需将 `request_timeout` 调大到 `120` 秒。
7. **宿主机资源注意**：外层开发机仅 15 GiB 内存且无 Swap，QEMU 实验机单进程约占 5.6 GiB，避免与多节点 Kind 集群并行运行以防内存耗尽导致 SSH 卡死。
