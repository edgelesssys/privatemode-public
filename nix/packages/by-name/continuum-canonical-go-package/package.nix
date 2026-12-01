{
  lib,
  buildGo127Module,
}:
buildGo127Module {
  pname = "continuum-canonical-go-package";
  version = lib.continuumVersion;

  src = lib.continuumRepoRootSrc [
    "go.mod"
    "go.sum"
  ];

  vendorHash = "sha256-Sl7d3xhL1YJlUz9LZxqMSSF+JpfrXgdBrI6BK8J+QS4=";

  doCheck = false;

  proxyVendor = true;
}
