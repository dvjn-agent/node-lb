# Operations

## Verify

Check the workloads and a Service:

    kubectl -n node-lb-system rollout status deployment/node-lb-controller
    kubectl -n node-lb-system rollout status daemonset/node-lb-forwarder
    kubectl get service <name> \
      -o jsonpath='{.status.loadBalancer.ingress[*].ip}'
    kubectl get events --field-selector involvedObject.name=<name>

List managed Services:

    kubectl get services -A -o json \
      | jq -r '.items[]
          | select(.metadata.annotations["node-lb.dvjn.dev/bound"])
          | "\(.metadata.namespace)/\(.metadata.name)"'

Inspect rules on a node that holds an address:

    nft list tables inet | grep node-lb-
    nft list table inet node-lb-<hash>

Test traffic from another host. Node-local traffic bypasses the prerouting rules.

With the Gateway API CRDs installed, check the proxy and its group Services:

    kubectl -n node-lb-system rollout status daemonset/node-lb-proxy
    kubectl -n node-lb-system get services -l app.kubernetes.io/managed-by=node-lb-proxy
    kubectl get gateways -A

Check that every forwarder reports. Each Node has a Lease `forwarder-<node>`
renewed every 10 seconds:

    kubectl -n node-lb-system get leases \
      -l app.kubernetes.io/managed-by=node-lb-forwarder \
      -o custom-columns=NAME:.metadata.name,RENEWED:.spec.renewTime

Upgrading from 0.2.0: the controller and the forwarder now read their
namespace from `POD_NAMESPACE`, which `deploy/node-lb.yaml` sets. A deployment
built from other manifests must set it on both, or they do not start.

After the upgrade, the forwarder replaces the agent. It adopts the agent's
nftables tables, so traffic continues while one replaces the other. Once the
controller has seen the forwarder of every Node with group addresses renew its
Lease, it deletes the agent's DaemonSet, ServiceAccount, ClusterRole and
ClusterRoleBinding, `node-lb-agent`; a tool that prunes deletes them first.
While a forwarder does not report, the agent stays, and the controller logs
which Nodes it waits for. The
0.2.0 proxy's Lease, Role and RoleBinding are gone once its last pod is. This
returns nothing:

    kubectl -n node-lb-system get lease/proxy.node-lb.dvjn.dev \
      role/node-lb-proxy rolebinding/node-lb-proxy \
      daemonset/node-lb-agent serviceaccount/node-lb-agent \
      clusterrole/node-lb-agent clusterrolebinding/node-lb-agent \
      --ignore-not-found

## Events

    kubectl get events --field-selector involvedObject.name=<name>

| Reason | Meaning |
| --- | --- |
| `InvalidGroupAddress` | An address is malformed. |
| `DuplicateGroupAddress` | Another node owns the address. |
| `AddressConflict` | Another Service owns the requested address and port. |
| `BoundAnnotationConflict` | The stored binding conflicts with another Service. |
| `Pending` | A required backend or address family is unavailable. |
| `AddressesWithdrawn` | The Node is not eligible, and its addresses are not advertised. The message names why, such as `forwarder not reporting`. |

## Uninstall

Do not delete the manifest first. Cleanup happens through reconciliation, and
shutdown does not flush rules or Service status.

1. Delete every Gateway of the `node-lb` class and wait until no group Service
   remains.
2. Remove every `node-lb.dvjn.dev/group.*` node annotation.
3. Wait until no managed Service and no `node-lb-*` table remains.
4. Delete the manifest, then the GatewayClass `node-lb` the controller
   created.

List group annotations:

    kubectl get nodes -o json \
      | jq -r '.items[]
          | .metadata.name as $node
          | (.metadata.annotations // {})
          | to_entries[]
          | select(.key | startswith("node-lb.dvjn.dev/group."))
          | "\($node)\t\(.key)"'

Remove each reported key:

    kubectl annotate node <node> <key>-

Confirm that the managed-Service query above and this command return nothing on
every node:

    nft list tables inet | grep node-lb-

Then remove the deployed resources:

    kubectl delete -f deploy/node-lb.yaml
    kubectl delete gatewayclass node-lb --ignore-not-found

## Deployment boundary

Run one deployment per cluster. Every forwarder owns the `node-lb-*` nftables
namespace and removes tables outside its desired state. Two deployments would
interfere.

`-loadbalancer-class` permits coexistence with a different implementation. Use
groups, not another deployment, to divide addresses within this implementation.
