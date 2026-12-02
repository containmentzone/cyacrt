# Toward multi-tenant clustering

A living inventory, not a plan of record. It lists what in cyac today
assumes one host and one trusted operator, and for each, a step that is
useful on a single node *and* moves toward Kubernetes (scheduling,
RuntimeClass, CSI, CNI). Nothing here is built.

Last reviewed against `main` 3f2e963 (2026-11-30); constraints updated 2026-12-02. When a PR removes or
changes a blocker, edit its row in the same PR.

## Target shape (assumed, not decided)

| cyac today | Kubernetes counterpart |
|---|---|
| `cybox` | 1-replica StatefulSet (scale 0/1 = stop/start), block PVC as root |
| `cyservice` | sidecar container in every box pod that uses it (see Constraints) |
| `cynetwork` / `cygateway` | Kube-OVN Subnet / VPC + vpc-nat-gateway |
| leases | Kube-OVN IPAM, fixed-IP annotations |
| `cydns@<gw>` | per-VPC resolver (CoreDNS or cydns as a Deployment) |
| ini files + generator | CRDs + a thin controller (cy* → Pod/PVC/Subnet) |
| ZFS image store + zvol clones | OpenEBS ZFS-LocalPV (block mode, clones, expansion; unverified) |
| Cloud Hypervisor driver | RuntimeClass backed by a containerd shim (see R1) |
| proxy table from local files | proxy with an informer |

Path chosen 2026-10-11: single-node k3s first, an existing cluster later.
KubeVirt and Cilium-as-substrate were rejected (see the networking
assessment of 2026-11-27).

## Constraints (set by aura)

- **Services may run as sidecars of every box** (2026-12-02). They are
  small and stateless, so each box pod gets its own copy instead of one
  shared, multi-homed service. State they keep (caches) need not be
  consistent across a network. This removes cross-node service
  placement and service multi-homing from the problem. Cost: sidecars a
  box uses share its pod netns and address, so two of them can't listen
  on the same port (today each service has its own address); ports
  must be checked per box at load.

## Inventory

Each row: what blocks, where it lives, the slow-move step.
**S** = useful on a single node now, **K** = only pays off on Kubernetes.

### Tenancy and identity

| # | Blocker | Where | Slow move |
|---|---|---|---|
| T1 | No tenant. Names are global across kinds and hosts. | `conf.ValidName`, `conf.Load` | **Decision owed.** Candidate: a conf subdirectory per tenant (`conf/<tenant>/<name>.cybox`) ≈ namespace. **S** |
| T2 | API auth is file permissions; `cyac` group ≈ root. | `nix/module.nix` (cyac group), `api.DefaultSocket` | `SO_PEERCRED` uid → tenant on the socket, then the same IdP as the proxy (OIDC) for remote API; maps to kube OIDC + RBAC. **S** |
| T3 | Proxy OIDC: group claim = access to everything. | PR #78 | Claim → tenant; a box is reachable by its tenant's group. **S** |
| T4 | `cyac shell`/`console` go through the root daemon, any box, optionally as root. | `server.command`, `server.console` | Gate by T2's tenant. Later: `kubectl exec` via CRI (needs R1). **S** |
| T5 | runc is trusted-only, chosen per box by whoever writes the file. | `Runtime=`, `services.cyac.defaultRuntime` | Per-tenant allowed runtimes; on kube, admission that rejects `runc` RuntimeClass for tenants. **K** |
| T6 | No quotas: CPU/memory/disk are whatever the file says. | `conf.Workload` | Per-tenant caps checked at load; kube ResourceQuota/LimitRange later. **S** |
| T7 | Guard philosophy is host vs box. Tenant vs tenant is new. | — | Write down the threat model before T1 lands. |

### Host-local state

| # | Blocker | Where | Slow move |
|---|---|---|---|
| H1 | The conf dir is the only source of truth. | `conf.Dir` | Keep `internal/conf` pure and make its types the CRD spec shape (no host paths in specs). Generator ≈ controller reconcile. **S** |
| H2 | Leases are files under one flock; pools are per host. | `internal/lease` | Put lease behind a small interface (Assign/Read); Kube-OVN IPAM replaces it. **S** |
| H3 | Address plan caps the *whole system*: 254 networks, 128 gateways, 128 service links, all in 10.42.0.0/16 (service links go away with sidecars). | `conf` (MaxNetworkIndex, MaxLinkIndex) | Accept on one node. On kube, Subnets are free-form; don't add code that assumes the /24-per-Index math outside `conf`/`render`. **K** |
| H4 | 10.42.0.0/16 is also k3s' default cluster CIDR. | — | On the k3s node, move k3s (`--cluster-cidr`), not cyac. **K** |
| H5 | Routes and per-host tokens are daemon files. | `<state>/routes/<box>.json` | Route = annotation on the box object, tokens = Secret. Keep the JSON shape. **K** |
| H6 | Image/disk metadata next to the zvols (`images/<id>.json`, `disks/<name>.json`). | `box.Images`, `run/workload.go` | Move what matters onto ZFS user properties (already proposed for seed truth); survives a volume moving with its dataset. **S** |
| H7 | DNS zones written to `/run/cyac-dns/<gw>.json` by every local start. | `dns.Dir`, `Runner.DNS` | Zone source behind an interface; on kube, built from the informer. **K** |
| H8 | ACME / local CA state in `/var/lib/cyac-proxy`. | `cmd/cyac` proxy, `localca` | Single replica is fine; for >1, autocert.Cache backed by a Secret or cert-manager. **K** |
| H9 | Lifecycle is systemd; every unit is `PartOf=cyac.target` and stops with it, not with the daemon. | `units`, `cybox@` | Fine per node. On kube the kubelet owns lifecycle; nothing to port. |

### Networking across nodes

| # | Blocker | Where | Slow move |
|---|---|---|---|
| N1 | A network is a Linux bridge on one host. | `render.Network` | Kube-OVN logical switch. Nothing to do on one node. **K** |
| N2 | A gateway is a netns on one host: the single egress for its networks. | `render.Gateway` | vpc-nat-gateway (pinned pod). WireGuard gateways become a pod with the wg config as Secret. **K** |
| N3 | Port security is nft MAC+IP pinning per bridge port. | `render` (`pinTable`) | OVN port security. Keep the rule "pinned at attach, not trusted from guest". **K** |
| N4 | Services are multi-homed by veth legs into each network + a /31 to the gateway. | `render.Service` | Gone on kube: a service is a sidecar in each box's pod, no Multus. **Open:** a sidecar shares the pod netns, so "net → svc → gw" as a separate egress path needs another seam. With R1's shim the VM sees only its tap into the pod netns, which gives a seam but not the path: the pod still needs routing/nft that sends tap traffic to the sidecars and keeps it off the uplink. For container boxes it needs nft by cgroup/uid inside the pod. **K** |
| N5 | Proxy reaches a box via the daemon dialing from *inside* it (setns / vsock). | `proxy/broker.go`, `driver.Runtime.Dial` | Broker becomes per-node; proxy picks the node from placement. On kube with OVN, the proxy needs a leg into tenant VPCs, or keeps a per-node broker (DaemonSet). **Decision owed.** **K** |
| N7 | A service's name resolves to its address on the network today. | `dns`, `render.Service` | As a sidecar it is the box's own pod: answer service names per box with an address the box can reach: 127.0.0.1 for container boxes, the pod-side address of the tap for VMs (guest loopback is the guest's). **K** |
| N6 | DNS is flat `<name>.cyac.internal`. | `render.Domain` | With T1: `<name>.<tenant>.cyac.internal`, or per-VPC resolvers keep names flat inside a tenant. **S** |

### Scheduling and runtime

| # | Blocker | Where | Slow move |
|---|---|---|---|
| R1 | The VM path (CH + own kernel + cyac-init + vsock agent, persistent root, growfs on `/dev/vda`) has no CRI. Kata loses systemd-as-PID1 and persistent root (kata-eval, 2026-10-26). | `runtime/cloudhypervisor`, `cmd/cyac-init` | **Biggest unknown.** Candidate: a containerd shim v2 that wraps `driver.Runtime` and maps a block PVC to the root disk. Fallback: kata-clh + the ~60-line boot shim from the k8s exploration. Prototype on single-node k3s. **K** |
| R2 | No placement: a unit runs where its file is. | generator | None needed on one node. On kube: node label/device plugin for `/dev/kvm`, nodeAffinity follows the PVC (local storage). **K** |
| R3 | runc / runsc are cyac drivers. | `runtime/runc` | Direct RuntimeClasses (runc default, `gvisor`). Lowest-risk first workload to move. **K** |
| R4 | No accounting of host CPU/memory. | — | requests/limits on kube. On one node, T6 is enough. **K** |
| R5 | `Runtime.Command`/`Dial` assume local vsock socket or netns path. | `driver.Runtime` | Keep the interface; R1's shim implements Exec/Attach over the same vsock agent. **K** |

### Storage

| # | Blocker | Where | Slow move |
|---|---|---|---|
| S1 | Root + data zvols are local to one pool; a box can't move. | `box.Store` | ZFS-LocalPV pins the PVC to its node, which is the same constraint. Moving = `zfs send/recv` by hand; replicated storage is out of scope. **K** |
| S2 | Image store is per host: each node unpacks and seeds itself. | `box.Images` | Per-node is acceptable. Seeding becomes a PVC clone from a per-node image snapshot (VolumeSnapshot) or an init step. Align dataset layout with ZFS-LocalPV before kube, so existing zvols can be imported. **S** |
| S3 | Resize happens on start, grow-only. | `run/workload.go` | CSI expansion; same grow-only rule. **K** |
| S4 | Reseed (image change) is a cyac operation that keeps the data disk. | `box/reseed.go` | Root PVC is replaced, data PVC stays: the split already matches. The swap must carry `ssh_host_*` from the old root to the new one, as reseed does. **K** |

### Proxy routing

| # | Blocker | Where | Slow move |
|---|---|---|---|
| P1 | Hosts are `<port>.<box>.<root>`: global box names. | `proxy.Host` | With T1: `<port>.<box>.<tenant>.<root>` or per-tenant root domains. **Decision owed** with T1. |
| P2 | The proxy's table reloads from local conf + leases + routes. | `proxy.Table` | Table source behind an interface (files now, informer later). **S** |
| P3 | One proxy process; on-demand ACME. | `cmd/cyac` proxy | One replica is fine; see H8 for more. |

## Suggested order

Each step stands on its own on one node, so the slow move never blocks
other work.

1. T7 threat model, then T1 (tenant in conf), then T2 (peer-uid auth), T3, N6, P1 together.
2. H2 lease interface, P2 table interface, H7 zone interface: the seams kube implementations plug into.
3. H6 seed truth on ZFS properties; S2 dataset layout check against ZFS-LocalPV.
4. Single-node k3s: R3 (runsc boxes and their service sidecars as plain pods) first, then the R1 prototype.
5. Kube-OVN for N1–N3 once R1 says VMs are viable.

## Decisions owed

- T1: what a tenant is (conf subdir ≈ namespace?).
- P1/N6: how tenant shows up in hostnames and DNS.
- N5: proxy into tenant VPCs vs per-node broker.
- R1: own containerd shim vs kata-clh + boot shim.
