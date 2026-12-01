---
name: push
description: Commit, version, tag, and push a completed James change when the user explicitly requests a release.
disable-model-invocation: true
---

# Push a James release

1. Inspect the worktree, staged diff, branch, and `origin`. Identify the changes the user wants released and leave unrelated edits out. If there is nothing to release, stop without bumping the version.
2. Bump `VERSION` using SemVer: patch for fixes, minor for features, and major for breaking changes. Check that the release tags are unused locally and on `origin`. Run checks appropriate to the change before committing.
3. Stage only the intended changes and `VERSION`, then commit with the repository's required co-author trailer. Create both `VERSION` and `vVERSION` tags (for example, `2.36.0` and `v2.36.0`) on the release commit.
4. Push the release branch to `origin`, then push the two tags to `origin`. Do not force-push or overwrite existing tags.
5. Verify the remote branch and both tags point to the release commit. Report the version, commit, and any step that failed. Do not claim deployment from a successful push.
