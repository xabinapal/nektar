# Nektar website

Astro builds the [homepage](https://nektar.dvzr.io) and
[Why Nektar?](https://nektar.dvzr.io/why/). Starlight builds the guide under
`/docs/`. The guide follows the latest software release. The application,
chart and website have independent versions.

## Get started

Use Node.js 26.13.1 or later in the Node 26 line, npm 12.2.3 or later in the
npm 12 line, and Make. Run the commands below from `website/`.

```sh
make dev
```

This installs dependencies when needed and starts the site at
`http://localhost:4321`. If Astro starts in the background, stop it with
`npx astro dev stop`.

## Customize

- Set the site details, colors, navigation and labels in `src/lib/site.ts`.
- Set the social image and critical font preloads in `src/lib/site-assets.ts`.
- Edit the homepage and Why Nektar in `src/pages/index.astro` and
  `src/pages/why.astro`. Edit the packet diagram in
  `src/components/site/PacketRoute.astro`.
- Edit chapters in `src/content/docs/docs/`. The order in
  `src/data/documentation.ts` controls the sidebar, pagination and search menu.
  Add each new chapter to this list.
- Pass indented examples to `Snippet` as exported strings, as in `gateway.mdx`.
  MDX strips leading spaces from multiline expressions inside JSX attributes.
- Build from the monorepo checkout. The API field lists use the generated
  CRDs in `../charts/nektar/crds/`.
- Shared components live in `src/components/site/`, Starlight overrides in
  `src/integrations/starlight/` and styles in `src/styles/`.
- Run `make build preview` to try full-text search. Pagefind indexes the
  chapters at build time. The development server lists the chapters directly.

## Configuration

Copy `.env.example` to `.env` for optional settings. Analytics is disabled by
default. To enable it, set `PUBLIC_ENABLE_CONSENT=true` and supply the Google
Analytics measurement ID in `PUBLIC_GA_MEASUREMENT_ID`. Keep the cookie list
in `src/data/cookies.ts` up to date. The build includes `PUBLIC_*` values in
the site, so use them only for public information.

`PUBLIC_CLOUDFLARE_COOKIE` lists `cf_clearance` under necessary cookies. It
defaults to `false` on GitHub Pages and `true` on Cloudflare. Set it to `true`
for GitHub Pages behind Cloudflare. Cloudflare controls when it sets the cookie.

Production builds generate `/sitemap.xml` and `/llms.txt`, with Markdown
alternatives for indexable pages such as `/docs/quick-start.md`. Add
`data-llms-ignore` to an element to exclude it from the Markdown. Run
`make build` and `make preview` to view these files locally.

`SITE_NOINDEX=true` marks built HTML pages `noindex` without changing the
sitemap, Markdown or integrations. To exclude individual pages from the
sitemap and Markdown, add their paths to `noindexPaths` in `src/lib/indexing.ts`.

Builds default to `https://nektar.dvzr.io/`. For a preview under a different
origin or path, export `ASTRO_SITE_ORIGIN` or `ASTRO_BASE_PATH`.

## Build and check

```sh
make bootstrap      # Install the locked dependencies
npx playwright install --only-shell chromium
make build          # Build the site in dist/
make preview        # Preview the existing build
make test           # Check the built site
make ci             # Run all checks, including browser tests
```

On Linux, Playwright may also need system dependencies (`--with-deps`). Run
`make help` to see all available commands.

To preview the GitHub project path locally, run
`ASTRO_SITE_ORIGIN=https://dvzrio.github.io ASTRO_BASE_PATH=/nektar make build preview`.

## Deploy

Select **GitHub Actions** in **Settings → Pages**, set the custom domain to
`nektar.dvzr.io` and point its DNS CNAME to `dvzrio.github.io`.
Allow `website-v*.*.*` tags in the `github-pages` environment if deployment
rules are enabled. The website uses the same GitHub App as the application
and chart (`APP_CLIENT_ID` variable and `APP_PRIVATE_KEY` secret).

On `main`, Release Please opens a separate website release PR. Changes under
`website/` count, including `docs:` commits. Merging the PR creates a
`website-vX.Y.Z` tag. The tag workflow runs `make ci` and deploys
the checked `website/dist/` to GitHub Pages.

## Maintenance

The temporary SVGO overrides in `package.json` address vulnerable selector
dependencies. Review the [upstream update](https://github.com/svg/svgo/pull/2357)
before removing them, and rerun the audit and SVG, artifact, and browser checks.

## License

Apache License 2.0. See [LICENSE](../LICENSE). The bundled Lilita One, Nunito
and JetBrains Mono fonts carry their own [OFL notices](public/fonts/).
