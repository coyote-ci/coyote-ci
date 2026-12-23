# Single-host Docker Compose installation

## First installation

Use the [public Docker Compose installation entry point](https://coyote-ci.com/docs/install/docker-compose/) for the pinned installer and the [single-host guide](https://github.com/coyote-ci/deployment-examples/tree/main/compose). For older releases, use the guide and distribution at the assembly commit in the selected [release manifest](../../docs/deployment.md#select-a-release).

### Start local evaluation

Use the [isolated evaluation procedure](https://github.com/coyote-ci/deployment-examples/blob/main/compose/single-host-compose.md#start-local-evaluation). Never expose disabled authentication beyond loopback.

### Run a proof build

The [proof-build procedure](https://github.com/coyote-ci/deployment-examples/blob/main/compose/single-host-compose.md#run-a-proof-build) lives with the acceptance tools.

### Check persistence and stop

See the [persistence checks](https://github.com/coyote-ci/deployment-examples/blob/main/compose/single-host-compose.md#check-persistence-and-stop).

## Authenticated deployment

See [authenticated deployment](https://github.com/coyote-ci/deployment-examples/blob/main/compose/single-host-compose.md#authenticated-deployment) for the operator procedure and [authentication](../../docs/guides/authentication.md) for product settings.

### Configure identity and ingress

See the [identity and ingress procedure](https://github.com/coyote-ci/deployment-examples/blob/main/compose/single-host-compose.md#configure-identity-and-ingress).

### Start privately and verify

See [startup and verification](https://github.com/coyote-ci/deployment-examples/blob/main/compose/single-host-compose.md#start-privately-and-verify).

## Storage and trust

See [product persistence boundaries](production-architecture.md#what-survives-a-failure).

## Maintenance and recovery

Use the [Compose maintenance guidance](https://github.com/coyote-ci/deployment-examples/blob/main/compose/single-host-compose.md#maintenance-and-recovery) for the selected release.