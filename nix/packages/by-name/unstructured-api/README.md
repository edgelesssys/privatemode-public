# Unstructured API

[`package.nix`](./package.nix) builds the Unstructured API container image from source.

## Updating

Most dependencies, such as Pillow, torch, LibreOffice and tesseract, come from nixpkgs and are
updated with `flake.lock`.

Renovate doesn't cover the following pins, so they're updated by hand. Watch upstream releases and
security advisories for them.

- `prepline-general`, the API server from [Unstructured-IO/unstructured-api](https://github.com/Unstructured-IO/unstructured-api)
- the overrides for `unstructured`, `unstructured-inference` and `unstructured-pytesseract`
- the Hugging Face models in `hfModels`

To update:

1. Upstream doesn't tag releases. Pick the commit that sets the new version in
   `prepline_general/api/__version__.py`, and update `version` and `rev`.
2. Set the versions of `unstructured`, `unstructured-inference` and `unstructured-pytesseract` to
   the ones in upstream's `uv.lock` at that commit.
3. Check which models upstream's `Dockerfile` downloads. Pin each model to its current Hugging Face
   revision, and get the file hashes with `curl -L <url> | sha256sum`.
4. Clear each changed `hash` and run `nix build .#unstructured-api.image`. Nix prints the
   expected hashes.
5. Run the E2E tests and the image reproducibility test on the branch.
