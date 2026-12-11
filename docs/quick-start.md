# Quick start

You need:

- A Kubernetes 1.30 or newer cluster with Linux nodes and nftables.
- `kubectl` access.
- An IP address whose traffic reaches one cluster node.

## Deploy Node LB

    kubectl apply -f deploy/node-lb.yaml
    kubectl -n node-lb-system rollout status deployment/node-lb-controller
    kubectl -n node-lb-system rollout status daemonset/node-lb-forwarder

The manifest also deploys the proxy for the [Gateway API](gateway.md). Its pods
serve nothing until the Gateway API CRDs are installed.

If another controller manages classless LoadBalancer Services, first configure a
[LoadBalancer class](configuration.md#loadbalancer-class).

## Assign an address

    kubectl annotate node <NODE_NAME> \
      node-lb.dvjn.dev/group.default=<NODE_IP>

## Create a Service

    kubectl create deployment web --image=nginx:alpine
    kubectl rollout status deployment/web
    kubectl expose deployment web \
      --name=web \
      --type=LoadBalancer \
      --port=80 \
      --target-port=80

## Test it

Wait for `<NODE_IP>` to appear under `EXTERNAL-IP`:

    kubectl get service web --watch

Then connect from a client that can reach the address:

    curl http://<NODE_IP>

## Clean up

    kubectl delete service web
    kubectl delete deployment web
    kubectl annotate node <NODE_NAME> node-lb.dvjn.dev/group.default-

Read [Configuration](configuration.md) for other address groups and traffic
policies. Follow [Operations](operations.md#uninstall) when uninstalling Node LB.
