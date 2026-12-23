# Coordinated maintenance reference

Maintenance orchestration is no longer shipped in the product. Site owners manage quiescence, backup, restoration and rollout. The product still enforces the [migration contract](database-migrations.md) and native [recovery command contract](native-authentication.md).

## Example: schema 76 authentication cutover

This is a historical compatibility boundary, not the current release target. Incompatible consumers must stay stopped while migration and recovery initialization complete. Explicit upgrade initialization preserves existing identities and adds a separate recovery principal. Do not roll back only the images across an incompatible schema change. Follow the selected release's guidance.

### Separate credential-generation acceptance

The stale-credential invariant requires proving that an old replica against the same database rejects an old descriptor after a higher generation is committed; restarting all replicas on the new descriptor alone does not demonstrate fencing. Full recovery and maintenance qualification is tracked in [#846](https://github.com/coyote-ci/coyote-ci/issues/846).