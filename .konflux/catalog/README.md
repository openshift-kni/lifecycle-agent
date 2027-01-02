# catalog.yaml

The catalog.yaml file was intentionally removed from the git repository because tt would be confusing to leave a static FBC here when we exclusively generate them at runtime to include them in the FBC container image.

However since the file must exist for the Makefile target to generate the bundle the Makefile was updated to create the file when necessary.

You can still run the target manually to generate the catalog.yaml file but its contents should not be committed, and it has been added to `.gitignore`.

## Seed generation for older LCA versions

The non-default `4.22-seed` channel contains the published LCA 4.22.0 through
4.22.4 bundles, with `lifecycle-agent.v4.22.4` as its head. These bundles use
seed format 4, before the local backup/restore change that introduces seed
format 5. Select this channel on the seed-generation cluster when producing
4.22 seed images for clusters running an older LCA, for example when upgrading
from OCP 4.20 to 4.22.

This channel is frozen: do not extend its upgrade graph during version bumps
or add bundles containing the new seed format. It reuses the existing published
bundle digests and deliberately excludes the rolling 4.22.5 bundle placeholder.
Catalog generation updates only the last bundle image, so it does not advance
the `4.22-seed` head.

`stable` remains the default channel. Both `stable` and `4.22` continue receiving
new releases, including the local backup/restore backport.

Tracked by [CNF-30687](https://redhat.atlassian.net/browse/CNF-30687).
