{
  description = "Privatemode vLLM images";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs =
    { self, nixpkgs }:
    let
      pkgs = import nixpkgs {
        system = "x86_64-linux";
        config.allowUnfree = true;
      };
      vllm = import ./nix/privatemode/package.nix { inherit pkgs; };
    in
    {
      legacyPackages.x86_64-linux.vllm = vllm;
      packages.x86_64-linux = {
        default = vllm.image;
        image = vllm.image;
        cpuImage = vllm.cpuImage;
        testTools = import ./nix/privatemode/test-tools.nix { inherit pkgs; };
      };
      formatter.x86_64-linux = pkgs.nixfmt;
      devShells.x86_64-linux.default = pkgs.mkShell {
        packages = with pkgs; [
          uv
          python312
          ruff
          shellcheck
          nixfmt
        ];
      };
    };
}
