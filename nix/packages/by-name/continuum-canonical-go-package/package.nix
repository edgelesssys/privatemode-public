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

  vendorHash = "sha256-8vEbnJAyhJnQn9jvwP5zr+oIn1zDglckksRah8GY/Ec=";

  doCheck = false;

  proxyVendor = true;
}
