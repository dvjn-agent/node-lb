# Configuration

## On a Node

Add addresses with a `node-lb.dvjn.dev/group.<name>` annotation:

    apiVersion: v1
    kind: Node
    metadata:
      name: node-a
      annotations:
        node-lb.dvjn.dev/group.default: 203.0.113.141,2001:db8::1

The value is a comma-separated list of IPv4 or IPv6 addresses. Traffic for each
address must reach the annotated node. The address does not need to appear in
`Node.status.addresses`.

A Node may have multiple groups:

    metadata:
      annotations:
        node-lb.dvjn.dev/group.default: 203.0.113.141
        node-lb.dvjn.dev/group.private: 10.0.0.20

If the same address appears on multiple Nodes, the Node with the
lexicographically first name owns it.

Remove a group with:

    kubectl annotate node node-a node-lb.dvjn.dev/group.default-

## On a Service

Create a normal LoadBalancer Service. A Service uses the `default` address group
unless it selects another group with the `node-lb.dvjn.dev/group` label:

    apiVersion: v1
    kind: Service
    metadata:
      name: web
      labels:
        node-lb.dvjn.dev/group: private
    spec:
      type: LoadBalancer
      selector:
        app: web
      ports:
        - port: 80
          targetPort: 8080

Set `spec.externalTrafficPolicy` when needed:

    spec:
      type: LoadBalancer
      externalTrafficPolicy: Local

- `Local` sends traffic only to ready endpoints on the receiving Node and
  preserves the client address.
- `Cluster` may send traffic to ready endpoints on any Node. This is the default.

Node LB assigns an address only when every Service port has a ready backend from
the same IP family.

### Optional LoadBalancer class

By default, Node LB manages classless LoadBalancer Services. If another
controller also manages them, set the same class on the Node LB controller and
agent in `deploy/node-lb.yaml`:

    args: ["-loadbalancer-class", "node-lb.dvjn.dev/loadbalancer"]

Then select that class on the Service:

    spec:
      type: LoadBalancer
      loadBalancerClass: node-lb.dvjn.dev/loadbalancer

`spec.loadBalancerClass` is immutable.
