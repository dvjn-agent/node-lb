# Node LB

A better NodePort for Kubernetes.

Node LB makes Services available on IP addresses routed to your nodes. Assign an
IP to a node, create a LoadBalancer Service, and use the Service on its normal
port.

## Get started

Follow the [quick start](docs/quick-start.md).

## Documentation

- [Configuration](docs/configuration.md)
- [Gateway](docs/gateway.md)
- [Operations](docs/operations.md)

## Development

    mise run check
    mise run e2e

## License

[MIT](LICENSE)
