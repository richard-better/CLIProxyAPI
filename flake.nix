{
  description = "CLIProxyAPI, packaged with Nix (richard-better fork)";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs =
    { self, nixpkgs }:
    let
      inherit (nixpkgs) lib;
      systems = [
        "aarch64-darwin"
        "x86_64-darwin"
        "aarch64-linux"
        "x86_64-linux"
      ];
      forAllSystems = f: lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      packages = forAllSystems (pkgs: rec {
        cli-proxy-api = pkgs.callPackage ./nix/package.nix { inherit self; };
        quota-share = pkgs.callPackage ./nix/quota-share.nix { };
        default = cli-proxy-api;
      });

      formatter = forAllSystems (pkgs: pkgs.nixfmt);
    };
}
