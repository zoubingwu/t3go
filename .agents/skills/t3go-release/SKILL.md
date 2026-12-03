---
name: t3go-release
description: Prepare or publish a t3go release, including a version bump, changelog, tagged GitHub Actions build, and release asset verification. Use for requests such as “ship a patch release” or “release t3go 0.1.1”.
---

Work from the repository root. Read `VERSION`, `UPSTREAM_VERSION`, the latest GitHub Release, and the commits since its tag. Fetch origin and update main by rebase, preserving unrelated local edits.

1. Use the requested version. For a patch release, increment the last released patch. An upstream compatibility series change starts the new major.minor at patch zero. Update `UPSTREAM_VERSION` only when the API compatibility target changes.
2. Set `VERSION` and prepend a dated section to `CHANGELOG.md` using `## X.Y.Z - YYYY-MM-DD`. Summarize user-visible changes from the actual diff. Update the README compatibility matrix for changed or newly tested workflows. Run `python3 scripts/release-notes.py "v$(cat VERSION)"` to preview the exact GitHub Release body.
3. Commit the scoped changes. For a preparation-only request, stop here. For a release request, push main, check the **Build and release** run for that commit, then create an annotated tag on that exact commit and push that single tag. If the tag exists, check its target before proceeding. Keep published tags fixed.
4. Follow the tag-triggered run through publication. The workflow builds macOS, Linux and Windows for amd64 and arm64, runs the compatibility check, and publishes six archives plus `SHA256SUMS`. For a transient failure, rerun failed jobs on that run. If a tagged source fix is necessary, report the failure and use a fresh version for the corrected release.
5. Use `gh release view` to verify the tag, published state and asset names. Download the assets to a temporary directory with `gh release download`, run `shasum -a 256 -c SHA256SUMS` there, and compare the release body with the changelog entry. Return the verified release link.
