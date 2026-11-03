# openshift-mcp

Read-only OpenShift/Kubernetes observability MCP server. Gives an AI agent
(the [SnappCloud bot](../snappcloud-bot)) cluster vision: pods, workloads,
services, OpenShift routes, events, container logs, quotas, PVCs, nodes, and
live pod metrics — summarized for LLM consumption. Built on the official
[MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk)
(streamable-HTTP, stateless).

**Read-only on `/mcp`.** The ClusterRole grants only `get`/`list`; the server
diagnoses issues and lets the agent recommend fixes. The optional debug pod
endpoint (below, off by default) is the one exception, and it acts as the user.

## Tools (19)

| Tool | Purpose |
|------|---------|
| `list_pods` | Pods with phase/ready/restarts/node + failure reason |
| `get_pod` | One pod in depth: containers, states, conditions, resources, events |
| `pod_logs` | Container logs; `previous=true` for pre-crash logs |
| `list_events` | Namespace events (scheduling, image pull, OOM, probes) |
| `list_workloads` | Deployments/StatefulSets/DaemonSets ready-vs-desired |
| `get_workload` | Rollout state, conditions, and the workload's pods |
| `list_services` / `get_service` | Services + endpoint readiness (selector mismatches) |
| `list_routes` | OpenShift Routes: host, target, TLS, admitted |
| `list_certificates` | Cert expiry from TLS secrets: subject/issuer/SANs/notAfter/days_left (public cert only, never keys). Needs secret-read Role in the namespace |
| `list_pvcs` | PVC phase/capacity/class |
| `get_quota` | ResourceQuota usage + LimitRanges |
| `list_policies` | Kyverno rules that apply to a kind in a namespace — Enforce/Audit, message, check — for validating a manifest before applying it. Match/exclude are evaluated server-side, so other namespaces are never named |
| `get_policy_report` | Violations recorded in a namespace's policy reports, failures first |
| `top_pods` | Live CPU/memory per pod (metrics.k8s.io) |
| `list_nodes` / `get_node` | Node readiness, pressure, taints, capacity |
| `get_resource` / `list_resource` | Generic read for any CRD/OpenShift kind (within RBAC) |
| `disruption_audit` | Cluster-wide drain-safety inventory: every PDB with status, owners and overlaps; every RabbitMQ/Redis/quorum-system instance with replicas and covering PDBs |
| `list_teams` | Team CRs: admins and namespaces with their environment |

Most tools take a required `namespace` — which lets the bot's authorization
layer enforce the caller's scope on both arguments and results.

`disruption_audit` and `list_teams` are the exception: cluster-wide by design,
with no namespace to enforce on. The bot marks them `clusterAdminOnly`.

### Disruption audit

`disruption_audit` is the data source for the bot's weekly best-practice report
(single-instance brokers/caches, drain-blocking and below-quorum PDBs). It
reports facts; the rules that turn them into findings live in the bot. The
server does the joins so the caller never pulls every pod:

- **PDBs**: spec (`minAvailable`/`maxUnavailable` exactly as written,
  `unhealthyPodEvictionPolicy`) and the disruption controller's computed status
  (`expectedPods`, `currentHealthy`, `desiredHealthy`, `disruptionsAllowed`), so
  percentages and rounding are already resolved the way eviction resolves them.
  `owners` are the controllers of the selected pods, with ReplicaSets resolved
  to their Deployment and with `replicas`, `images` and `operatorKind`.
  `overlapsWith` lists the other PDBs selecting the same running pod: eviction
  refuses such a pod outright. Selectors follow eviction semantics (nil matches
  nothing, `{}` matches the whole namespace), and pending, terminating and
  finished pods never count as overlap, because eviction does not check them.
- **Instances**: `RabbitmqCluster` (`spec.replicas`, default 1) and the opstree
  `Redis`, `RedisReplication`, `RedisCluster` (leaders) and `RedisSentinel` CRs
  (`source: operator`), plus Deployments and StatefulSets with no controlling
  owner whose image names `redis`, `rabbitmq` or a quorum image
  (`source: image`). `quorum_images` overrides the quorum keyword list; only
  StatefulSets count as quorum systems. `pdbs` is matched against the pod
  template, so a member that is down at scan time does not change it. A
  Bitnami release in replication mode (a `master` and a `replica` StatefulSet
  sharing `app.kubernetes.io/instance`) is one instance: the master, with the
  replica StatefulSet as `replicaWorkload` and its size as `readReplicas`.
- **namespaces**: `snappcloud.io/team` and `environment` for every namespace
  mentioned, plus all its `labels` so the caller can exclude namespaces by
  label; an unlabelled one comes back as `{}`.
- **notInstalled**: CRDs this cluster does not serve. Any other list error,
  including a forbidden one, fails the call: a partial inventory would read as
  "nothing wrong".

Every list is paged with `continue` tokens, so nothing is truncated. The
`snappcloud.io/best-practice-ignore` annotation on a PDB, CR or workload is
passed through as `ignore`.

### Redaction

`get_resource` is the only tool that returns a raw object, so it is the only
path an inline credential can take into an answer. Before returning, it replaces
credential **values** — leaving the fields that hold them in place:

- fields named for a credential (`password`, `token`, `clientSecret`, `apiKey`,
  `authorization`, …), including `env` entries whose *name* is credential-like;
- URL userinfo: `https://user:pass@host` → `https://user:[redacted]@host`, so the
  endpoint stays visible;
- sensitive command-line flags (`-remoteWrite.basicAuth.password=…`), the form
  operator `extraArgs` use;
- an inline Route TLS private key (`spec.tls.key`), recognised by its siblings —
  the certificate is public and is kept.

References are never redacted: `secretKeyRef`, `secretName` and friends name a
Secret rather than carrying one, and "which secret does this use" has to stay
answerable. Detection is name-driven, never entropy-driven — guessing at
"random-looking" strings would redact image digests, UIDs and resource versions.

The response reports how many values were replaced, so the model can say a
password is set inline without revealing it.

## Run

```bash
make run-http                 # streamable HTTP on :8080/mcp
make run-mcp                  # stdio (local MCP clients)
K8S_KUBECONFIG=~/.kube/config make run-http   # outside a cluster
```

Env: `K8S_KUBECONFIG`, `K8S_CONTEXT`, `K8S_TIMEOUT` (30s), `K8S_QPS` (50),
`K8S_BURST` (100). In-cluster it uses the ServiceAccount.

### Testing with mcp-cli

`cmd/mcp-cli` is a small MCP client for poking at the server by hand. It talks
to the HTTP endpoint (`-url`, default `http://localhost:8080/mcp`) or spawns a
stdio server (`-cmd`). `key=value` arguments are typed from the tool's schema.

```bash
make cli
bin/mcp-cli info                                   # server version + instructions
bin/mcp-cli tools -v                               # tools with input schemas
bin/mcp-cli call list_pods namespace=default limit=5
bin/mcp-cli call list_events namespace=default warnings_only=true -raw
bin/mcp-cli -cmd "bin/openshift-mcp -mcp" call get_pod namespace=default name=web-0
bin/mcp-cli call list_resource -json '{"group":"batch","version":"v1","resource":"jobs","namespace":"default"}'
```

## Deploy

The Helm chart lives in the ArgoCD apps repo at `core/helm/apps/openshift-mcp`
(Deployment, Service, ServiceAccount, read-only ClusterRole/Binding, private
HTTPProxy at `openshift-mcp.apps.private.<region_hostname>/mcp`, NetworkPolicy
restricted to the ingress namespace) and is registered in
`newcluster-bootstrap`. Add each deployed region to the bot's
`agent.clusters[].servers` as `- name: k8s`. Extra CRDs can be exposed through
`get_resource`/`list_resource` via read-only rules in `rbac.extraRules`.

## Debug pods (`/debug/mcp`, optional)

A short-lived pod in a tenant namespace with network tools, for checks that
need to run *from* that namespace (DNS, connectivity, TLS, policy). Off unless
`DEBUG_POD_ENABLED=true`.

| Tool | Purpose |
|------|---------|
| `debug_pod_start` | Create the pod in a namespace and wait until it runs (or report why it cannot) |
| `debug_pod_exec` | Run one shell command in it and return the output |
| `debug_pod_finish` | Make it exit; it is then deleted automatically |
| `debug_pod_list` | The caller's debug pods in a namespace |

- **As the caller.** Every API call impersonates the user in `X-Remote-User`
  (with their OpenShift groups), so their RBAC decides and the audit log names
  them. ServiceAccounts and `system:` users are refused. The endpoint requires
  its own bearer token (`DEBUG_POD_TOKEN`, 32+ characters), because whoever
  holds it may name any user. The ServiceAccount needs `impersonate` on users
  and groups, and `list` on `user.openshift.io` groups.
- **Create-only.** The pod is a Job (`backoffLimit: 0`,
  `activeDeadlineSeconds`, `ttlSecondsAfterFinished`). Finish touches a file
  the pod waits on, so it exits 0; the Job controller deletes Job and pod. The
  caller needs `create` on `jobs` and `pods/exec` (the default `edit` role),
  never `delete`. A pod that is never finished stops at its deadline.
- **Only its own pods.** Exec and finish reach only a running pod labelled
  `snappcloud.io/debug-pod=true` whose `snappcloud.io/requested-by` is the
  caller.
- **Starts now or says why.** Small requests equal to limits, `IfNotPresent`
  pull, optional `priorityClassName`. Quota refusals, `FailedScheduling` and
  image pull errors are returned as soon as they appear.
- **Locked down.** Non-root, all capabilities dropped (no ping or tcpdump),
  no privilege escalation, no ServiceAccount token, RuntimeDefault seccomp.

| Env | Default | |
|-----|---------|--|
| `DEBUG_POD_ENABLED` | `false` | |
| `DEBUG_POD_IMAGE` | — | required when enabled; needs `sh` and the tools (e.g. netshoot) |
| `DEBUG_POD_TOKEN` | — | required when enabled |
| `DEBUG_POD_CPU` / `DEBUG_POD_MEMORY` | `200m` / `256Mi` | request = limit |
| `DEBUG_POD_LIFETIME` | `15m` | `activeDeadlineSeconds` |
| `DEBUG_POD_TTL` | `30s` | `ttlSecondsAfterFinished` |
| `DEBUG_POD_START_TIMEOUT` | `60s` | how long start waits for Running |
| `DEBUG_POD_EXEC_TIMEOUT` | `60s` | per command, also the maximum |
| `DEBUG_POD_MAX_OUTPUT` | `65536` | bytes per command |
| `DEBUG_POD_PRIORITY_CLASS` | — | optional |
