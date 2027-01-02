{
  description = "cradle";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";
    # Go 1.27-built staticcheck (go-tools) and deadcode (gotools); nixos-26.05
    # ships Go 1.26-built versions that cannot analyze Go 1.27 packages.
    nixpkgs-tools.url = "github:NixOS/nixpkgs/nixos-26.11";
    # The components and themes of the proxy's pages.
    cy-design-system.url = "github:makethisright/cy-design-system/453c57298a7625b81c80982f3b158ba92a4c6e50";
  };

  outputs =
    {
      self,
      nixpkgs,
      nixpkgs-tools,
      cy-design-system,
    }:
    let
      forAllSystems =
        f:
        nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" ] (
          system:
          f (
            import nixpkgs {
              inherit system;
              # GHSA-v7p5-939x-236r affects QCOW2; cradle only uses raw ZFS zvols.
              config.permittedInsecurePackages = [ "cloud-hypervisor-53.1" ];
            }
          ) nixpkgs-tools.legacyPackages.${system}
        );
      mkApp = pkgs: name: runtimeInputs: text: {
        type = "app";
        program = nixpkgs.lib.getExe (
          pkgs.writeShellApplication {
            inherit name runtimeInputs text;
          }
        );
      };
    in
    {
      # cradle (Go binaries) and pages (HTML/panel assets) build independently;
      # default combines them by embedding pages into cradle (-tags embedpages).
      packages = forAllSystems (
        pkgs: _toolsPkgs: rec {
          cradle = pkgs.callPackage ./nix/package.nix {
            buildGoModule = pkgs.buildGo127Module;
            commit = self.shortRev or self.dirtyShortRev or "";
          };
          # The proxy's HTML pages and admin panel. For another theme,
          # pages.override { theme = "cyberacme"; } or default.override { theme = "cyberacme"; }.
          pages = pkgs.callPackage ./nix/pages.nix { inherit cy-design-system; };
          default = pkgs.callPackage ./nix/combined.nix { inherit cradle pages; };
          # A Cloud Hypervisor guest vmlinux from nixpkgs' default kernel. On NixOS,
          # services.cradle.buildGuestKernel builds one from the host's kernel.
          guest-kernel = pkgs.callPackage ./nix/guest-kernel.nix { inherit (pkgs.linux) src version; };
        }
      );

      apps = forAllSystems (
        pkgs: toolsPkgs:
        let
          go = pkgs.go_1_27;
        in
        {
          gofmt = mkApp pkgs "cradle-gofmt" [ go ] ''
            unformatted=$(gofmt -l .)
            [ -z "$unformatted" ] || { echo "$unformatted"; exit 1; }
          '';
          pages = mkApp pkgs "cradle-pages" [ ] ''
            pages=${self.packages.${pkgs.stdenv.hostPlatform.system}.pages}/share/cradle/pages
            install -Dm644 -t internal/pages/html "$pages"/*.html
            install -Dm644 -t internal/panel/html "$pages"/panel/*
          '';
          vet = mkApp pkgs "cradle-vet" [ go ] ''
            if [ "$#" -eq 0 ]; then set -- ./...; fi
            exec go vet "$@"
          '';
          test = mkApp pkgs "cradle-test" [ go pkgs.nftables pkgs.util-linux ] ''
            if [ "$#" -eq 0 ]; then set -- ./...; fi
            exec go test "$@"
          '';
          staticcheck = mkApp pkgs "cradle-staticcheck" [ go toolsPkgs.go-tools ] ''
            if [ "$#" -eq 0 ]; then set -- ./...; fi
            exec staticcheck "$@"
          '';
          deadcode = mkApp pkgs "cradle-deadcode" [ go toolsPkgs.gotools pkgs.gnused ] ''
            if [ -n "''${GITHUB_ACTIONS:-}" ]; then
              deadcode -test \
                -f '{{range .Funcs}}::warning file={{.Position.File}},line={{.Position.Line}},col={{.Position.Col}}::unreachable func: {{.Name}}{{println}}{{end}}' \
                ./... | sed "s|file=$PWD/|file=|"
            else
              if [ "$#" -eq 0 ]; then set -- ./...; fi
              exec deadcode -test "$@"
            fi
          '';
        }
      );

      devShells = forAllSystems (
        pkgs: toolsPkgs: {
          default = pkgs.mkShell {
            inputsFrom = [ self.packages.${pkgs.system}.cradle ];
            packages = [
              pkgs.gopls
              toolsPkgs.go-tools
              toolsPkgs.gotools
            ] ++ self.packages.${pkgs.system}.cradle.runtimeTools;
          };
        }
      );

      # Host setup for NixOS: `imports = [ cradle.nixosModules.default ];`
      nixosModules.default = import ./nix/module.nix self;
    };
}
