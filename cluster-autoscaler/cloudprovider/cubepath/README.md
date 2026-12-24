# Cluster Autoscaler for CubePath

The CubePath cloud provider for the Kubernetes Cluster Autoscaler scales worker nodes in CubePath managed Kubernetes clusters.

## Prerequisites

- A CubePath Kubernetes cluster
- An API token from [my.cubepath.com/account/tokens](https://my.cubepath.com/account/tokens)

## Environment Variables

| Variable | Required | Description |
|---|---|---|
| `CUBEPATH_API_TOKEN` | Yes | API bearer token for authentication |
| `CUBEPATH_CLUSTER_UUID` | Yes | UUID of the Kubernetes cluster |
| `CUBEPATH_API_URL` | No | API base URL (default: `https://api.cubepath.com`) |

### Using a token limited to projects

If you mount the token by hand (a Secret you create yourself, outside a cluster that CubePath manages), create it limited to the project of the cluster, with the Kubernetes scopes only, in the API tokens page. The autoscaler calls only the routes of the cluster it serves (`GET` and `PATCH` of its node pools and `DELETE` of one node), all of them inside that project, so a limited token is enough and leaks nothing about other projects. A token created by a project collaborator is limited to projects too; its creator needs the Project lead (admin) level in the project of the cluster, because scaling a pool is an admin action there.

The token of a cluster that CubePath manages for you is already tied to its cluster and is not affected.

If the project of the cluster is not in the token, or the creator no longer has access to it, the API answers 404 (not found) for the cluster: the same answer as for a cluster that does not exist, so check the projects of the token before looking for another cause.

## How It Works

1. The autoscaler periodically fetches node pools from the CubePath API.
2. When pods are unschedulable, it scales up node pools by calling the scale endpoint.
3. When nodes are underutilized, it removes individual nodes via the delete endpoint.
4. Nodes are matched by provider ID (`cubepath://<vps_id>`) or by node name.

## Node templates, labels and taints

To decide which pool to grow, the autoscaler builds a node template for each pool. The template copies the `labels` and
`taints` of the pool as the API returns them, adds the `node.kubernetes.io/instance-type` label with the plan name, and
takes CPU, memory and storage from the plan. A pending pod with a matching `nodeSelector` or toleration therefore makes
the right pool grow.

## Spot pools

A pool whose plan is spot (`Plan.Spot`, from the plan returned by the API) can run out of capacity. When a worker of a
spot pool has the VPS status `failed`, the autoscaler reports it as a failed creation of class `OutOfResources` with the
code `SPOT_CAPACITY_UNAVAILABLE`. The core then backs the node group off and deletes the node. Failed workers of
non-spot pools are not reported this way.

To fall back to another pool while the spot pool is backed off, use the priority expander. The `price` expander does not
work with this provider. Run the autoscaler with `--expander=priority` and create the ConfigMap
`cluster-autoscaler-priority-expander` in `kube-system`. Its keys are priorities (higher wins) and its values are regular
expressions matched against the node group id, which is the UUID of the node pool (not its name):

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: cluster-autoscaler-priority-expander
  namespace: kube-system
data:
  priorities: |-
    10:
      - <uuid of the normal pool>
    50:
      - <uuid of the spot pool>
```

See `examples/cluster-autoscaler-deployment.yaml` for the flag and the ConfigMap.

## Deployment

See the [examples](examples/) directory for Kubernetes manifests.

```bash
kubectl create -f examples/cluster-autoscaler-secret.yaml
kubectl create -f examples/cluster-autoscaler-deployment.yaml
```
