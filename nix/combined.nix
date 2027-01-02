# Combines cradle and cradle-pages into one self-contained package by building
# cradle with -tags embedpages so the selected theme's pages and admin panel
# are embedded in the binaries.
{
  cradle,
  pages,
  # The look of the proxy's pages: any theme cy-design-system has.
  theme ? "cy",
  # The themes the admin panel offers besides it.
  panelThemes ? pages.themes,
}:

let
  selectedPages = pages.override { inherit theme panelThemes; };
in
cradle.override { pages = selectedPages; }
