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

  vendorHash = "sha256-79sWmFWk7uWWMjY+RH1hB3uhCf5woogY6yV6rG+81Bg=";

  doCheck = false;

  proxyVendor = true;
}
