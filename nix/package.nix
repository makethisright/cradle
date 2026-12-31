{
  lib,
  stdenv,
  buildGoModule,
  makeWrapper,
  installShellFiles,
  iproute2,
  nftables,
  util-linux,
  e2fsprogs,
  gnutar,
  cloud-hypervisor,
  procps,
  wireguard-tools,
  pages ? null,
  commit ? "",
}:

let
  # Everything cradle execs, but zfs: that has to match the host's kernel
  # module, so it comes from the host (the NixOS module puts it on PATH).
  runtimeTools = [
    iproute2
    nftables
    util-linux
    e2fsprogs
    gnutar
    cloud-hypervisor
    procps # sysctl, for `cradle run`
    wireguard-tools # wg, for cradle-wg
  ];
  version = lib.fileContents ../VERSION;
in
buildGoModule {
  pname = "cradle";
  inherit version;

  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.difference (lib.fileset.unions [
      ../go.mod
      ../go.sum
      ../cmd
      ../internal
    ]) (lib.fileset.unions [
      ../internal/pages/web
      ../internal/panel/web
    ]);
  };
  ldflags = [
    "-X github.com/makethisright/cradle/internal/version.Release=${version}"
  ] ++ lib.optional (commit != "") "-X github.com/makethisright/cradle/internal/version.Commit=${commit}";
  vendorHash = "sha256-UsEJ9Xsi7G29b0UzUuUziH3n8pbPzwqD765EefNUFhI=";
  subPackages = [
    "cmd/cradle"
    "cmd/cradle-github"
    "cmd/cradle-init"
    "cmd/cradle-inject"
    "cmd/cradle-migrate"
    "cmd/cradle-proxy"
    "cmd/cradle-wg"
  ];
  # cradle-init runs before, and beside, any image, so it must be static.
  env.CGO_ENABLED = 0;

  tags = lib.optional (pages != null) "embedpages";

  nativeBuildInputs = [
    makeWrapper
    installShellFiles
  ];
  preBuild = lib.optionalString (pages != null) ''
    install -Dm644 -t internal/pages/html ${pages}/share/cradle/pages/*.html
    install -Dm644 -t internal/panel/html ${pages}/share/cradle/pages/panel/*
  '';
  # Completion scripts ask `cradle __complete` for box, port, tenant, token
  # and credential names when they run, so they need no rebuild.
  postInstall =
    lib.optionalString (stdenv.buildPlatform.canExecute stdenv.hostPlatform) ''
      installShellCompletion --cmd cradle \
        --bash <($out/bin/cradle completion bash) \
        --fish <($out/bin/cradle completion fish) \
        --zsh <($out/bin/cradle completion zsh)
    ''
    + lib.optionalString (pages != null) ''
      cp -r ${pages}/share/doc $out/share/
    ''
    + ''
      mkdir -p $out/libexec/cradle
      mv $out/bin/cradle-init $out/libexec/cradle/
      wrapProgram $out/bin/cradle --prefix PATH : ${lib.makeBinPath runtimeTools} \
        --set-default CRADLE_INIT $out/libexec/cradle/cradle-init
      wrapProgram $out/bin/cradle-wg --prefix PATH : ${
        lib.makeBinPath [
          iproute2
          wireguard-tools
        ]
      }
    '';

  passthru = { inherit runtimeTools; } // lib.optionalAttrs (pages != null) { inherit pages; };

  meta = {
    description = "Disk-backed VMs under Cloud Hypervisor, behind a closed-by-default proxy";
    mainProgram = "cradle";
    platforms = lib.platforms.linux;
  };
}
