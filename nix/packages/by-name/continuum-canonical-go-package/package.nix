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

  vendorHash = "sha256-nNKCt+22IynoJI0YRuBtV4fY2RbbH04DvmDHaZZuoKM=";

  doCheck = false;

  proxyVendor = true;
}
