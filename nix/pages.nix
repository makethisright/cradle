# The HTML pages (internal/pages/web), rendered with cy-design-system's
# components into Go templates, and the admin panel (internal/panel/web),
# installed under share/cradle/pages for the chosen theme and selectable panel
# themes.
{
  lib,
  stdenvNoCC,
  importNpmLock,
  esbuild,
  nodejs,
  python3,
  writeText,
  cy-design-system,
  # The look of the proxy's pages: any theme cy-design-system has.
  theme ? "cy",
  # The themes the admin panel offers besides it.
  panelThemes ? lib.attrNames cy-design-system.themes,
}:

let
  inherit (cy-design-system) themes;
  # React, in the versions the design system locks.
  nodeModules = importNpmLock.buildNodeModules {
    npmRoot = cy-design-system.outPath;
    inherit nodejs;
  };
  panelModules = importNpmLock.buildNodeModules {
    npmRoot = ../internal/panel/web;
    inherit nodejs;
  };
  # All themes rendered once, so changing theme or panelThemes doesn't re-run
  # esbuild or font subsetting.
  allThemes = stdenvNoCC.mkDerivation {
    name = "cradle-pages-themes";
    src = lib.fileset.toSource {
      root = ../internal;
      fileset = lib.fileset.unions [
        ../internal/pages/web
        ../internal/panel/web
      ];
    };

    nativeBuildInputs = [
      esbuild
      nodejs
      (python3.withPackages (ps: [
        ps.fonttools
        ps.brotli
      ]))
    ];

    # The pages use ASCII only, so woff2 fonts are subsetted to ASCII. Other fonts
    # aren't modified. Font and panel package licenses are shipped with the pages.
    buildPhase = ''
      ln -s ${panelModules}/node_modules panel/web/
      esbuild panel/web/panel.jsx --bundle --minify --jsx=automatic --outdir=bundled \
        --define:process.env.NODE_ENV='"production"' --alias:cy=${cy-design-system}/packages/cy/components/bundle.js
      cp panel/web/panel.html bundled/
      mkdir -p $out/panel-licenses
      for license in ${panelModules}/node_modules/{,@*/}*/LICENSE*; do
        package=''${license%/*}
        package=''${package#*/node_modules/}
        cp "$license" "$out/panel-licenses/''${package//\//-}.txt"
      done
      cd pages/web
      ln -s ${nodeModules}/node_modules .
    ''
    + lib.concatMapStrings (t: ''
      mkdir -p fonts/${t.id} $out/${t.id}/licenses
      for font in ${t.fonts}/*; do
        case $font in
          *-latin-ext.woff2) ;;
          *.woff2) pyftsubset "$font" --unicodes=U+0020-007E --flavor=woff2 --output-file="fonts/${t.id}/$(basename "$font")" ;;
          *.txt) cp "$font" $out/${t.id}/licenses/ ;;
          *) cp "$font" fonts/${t.id}/ ;;
        esac
      done
    '') (lib.filter (t: t.fonts != null) (lib.attrValues themes))
    + ''
      node build.mjs ${cy-design-system} ${writeText "themes.json" (builtins.toJSON themes)} fonts ../../bundled $out
    '';
    dontInstall = true;
  };
  otherThemes = lib.remove theme (lib.unique panelThemes);
in
stdenvNoCC.mkDerivation {
  name = "cradle-pages";
  dontUnpack = true;
  installPhase = ''
    install -Dm644 -t $out/share/cradle/pages ${allThemes}/${theme}/*.html
    install -Dm644 -t $out/share/cradle/pages/panel \
      ${allThemes}/${theme}/panel/panel.html \
      ${allThemes}/${theme}/panel/panel.js \
      ${allThemes}/${theme}/panel/panel.css
    brands=
    for other in ${toString otherThemes}; do
      cat ${allThemes}/$other/panel/brand.css >> $out/share/cradle/pages/panel/panel.css
      brands+=$(< ${allThemes}/$other/panel/brand.html)
    done
    substituteInPlace $out/share/cradle/pages/panel/panel.html --replace-fail '<!-- themes -->' "$brands"
    for embedded in ${toString ([ theme ] ++ otherThemes)}; do
      if [ -d ${allThemes}/$embedded/licenses ]; then
        install -Dm644 -t $out/share/doc/cradle/fonts/$embedded ${allThemes}/$embedded/licenses/*
      fi
    done
    install -Dm644 -t $out/share/doc/cradle/panel ${allThemes}/panel-licenses/*
  '';

  passthru = {
    themes = lib.attrNames themes;
    all = allThemes;
  };
}
