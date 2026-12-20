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

  vendorHash = "sha256-Cg0myA7eT0tHoKPkZG8ZOC0StfJ8PTdKz9WA+NTmyZo=";

  doCheck = false;

  proxyVendor = true;
}
