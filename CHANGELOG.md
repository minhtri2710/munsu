# Changelog

munsu is pre-release: releases are semver tags `v0.x.y`, and any of them can change commands and
files without compatibility shims. Each release lists those changes under **Breaking**, then
other notable changes. `scripts/release.sh <tag>` builds a tag's stamped binaries; it never creates
or pushes the tag.

## Unreleased

No release has been tagged yet, so the first one is measured against no earlier release.

### Breaking

- None yet.

### Changes

- `scripts/release.sh <tag>` builds stamped darwin and linux binaries of an existing tag.
