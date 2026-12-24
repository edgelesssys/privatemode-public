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

  vendorHash = "sha256-RqbxLmi4ahrGfgX0b7ZXUALf0J9dyaOcKSrvsUNJjBk=";

  doCheck = false;

  proxyVendor = true;
}
