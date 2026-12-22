# Releasing

A release is a `v<semver>` tag, such as `v0.1.0`. Pushing one runs `.github/workflows/release.yaml`, the only workflow that publishes anything.

## Cut a release

CI runs on every push to `main`. Wait until `CI OK` has passed on the `main` commit you're releasing, then tag it:

```sh
git fetch origin
gh run list --workflow ci.yaml --commit "$(git rev-parse origin/main)"
git tag v0.1.0 origin/main
git push origin v0.1.0
```

Tag only `origin/main`, never a branch or a pull request's checkout: the tagged commit's own `release.yaml` runs, with the release credentials.

Before building anything, the release workflow refuses a tag whose commit isn't on `main`, or that has no `CI OK` check from GitHub Actions or one that didn't succeed. It doesn't wait for a CI run still in progress.

If the workflow fails:

- **The guard refused the tag:** nothing was published. Re-run the workflow once `CI OK` is green on the tagged commit; a tag on a commit outside `main` is never accepted.
- **Any other failure:** fix the cause and release the next patch version; never move or reuse a published tag. Once the release is published, the version is burnt anyway: releases are immutable, so a re-run for a published tag stops at GoReleaser's preflight check before building anything.

## What it publishes

For tag `v0.1.0`:

- **GitHub release** `v0.1.0`: the linux amd64 and arm64 binaries (`cloudflare-aop-controller_0.1.0_linux_amd64.tar.gz`, `…_arm64.tar.gz`), `checksums.txt` and its keyless signature bundle `checksums.txt.sigstore.json`, and the changelog. goreleaser builds them (`.goreleaser.yaml`).
- **Image** `ghcr.io/sikhlana/cloudflare-aop-controller:v0.1.0`: one multi-arch image for linux/amd64 and linux/arm64 on distroless static, non-root, with an SBOM attached by buildx, a keyless cosign signature, and a GitHub build-provenance attestation of its digest.
- **Chart** `oci://ghcr.io/sikhlana/charts/cloudflare-aop-controller`, version `0.1.0` and app version `0.1.0`, so its default image is `v0.1.0`, with a keyless cosign signature.

Every signature is keyless: cosign signs with the release workflow's GitHub OIDC identity and records it in Sigstore's public transparency log.

## Verify it

The identity every signature names is the release workflow at a tag:

```sh
identity='^https://github.com/sikhlana/cloudflare-aop-controller/\.github/workflows/release\.yaml@refs/tags/v'
issuer='https://token.actions.githubusercontent.com'
```

The image's signature, provenance and SBOM:

```sh
cosign verify ghcr.io/sikhlana/cloudflare-aop-controller:v0.1.0 \
  --certificate-identity-regexp "${identity}" --certificate-oidc-issuer "${issuer}"
gh attestation verify oci://ghcr.io/sikhlana/cloudflare-aop-controller:v0.1.0 --repo sikhlana/cloudflare-aop-controller
docker buildx imagetools inspect ghcr.io/sikhlana/cloudflare-aop-controller:v0.1.0 --format '{{ json .SBOM }}'
```

The chart's signature and its versions:

```sh
cosign verify ghcr.io/sikhlana/charts/cloudflare-aop-controller:0.1.0 \
  --certificate-identity-regexp "${identity}" --certificate-oidc-issuer "${issuer}"
helm show chart oci://ghcr.io/sikhlana/charts/cloudflare-aop-controller --version 0.1.0
```

The binaries, after downloading `checksums.txt`, `checksums.txt.sigstore.json` and the archives from the GitHub release:

```sh
cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp "${identity}" --certificate-oidc-issuer "${issuer}"
sha256sum --check --ignore-missing checksums.txt
```

Deploy the image by the digest `cosign verify` prints, not by its tag.

## Try it locally

`goreleaser release --snapshot --clean --skip=publish,sign` builds the binaries, the archives and one image per platform (tagged with the platform, such as `v0.0.0-amd64`) without pushing or signing anything; it needs Docker. `goreleaser check` validates `.goreleaser.yaml`, as CI does.
