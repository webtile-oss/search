---
name: webtile-search
description: External web and primary-source search on this machine. Use Webtile Search (webtile-search) via MCP tools search, search_batch, lookup, and engines when discovering documentation, packages, repositories, papers, or web results, or verifying citations. Hand off known URLs or sitemap discovery to webtile-scrape, local workspace code intelligence to webtile-focus, and local bug-pattern memory to webtile-track when installed.
---
<!-- webtile-search:managed -->

# Webtile Search

Webtile Search is a single-binary search engine and native MCP server shared across agent sessions so upstream rate limits, circuit breakers, and short-lived caches stay coordinated without duplicating connections per subagent.

Use the MCP tools from the `webtile-search` server when connected: `search`, `search_batch`, `lookup`, and `engines`. Otherwise run the matching `webtile-search` CLI command in a shell.

## Tools and when to use them

- **`search`**: Run a single query across zero-key primary-source verticals (`code`, `packages`, `papers`, `discussions`, `reference`, `docs`, `news`) and web metasearch (`auto`, `web`). Use `includeDomains` / `excludeDomains` and `timeRange` to narrow results, and inspect `status` (`ok`, `partial`, `unavailable`) plus `engines[]` telemetry rather than assuming an empty list means nothing exists.
- **`search_batch`**: Run 1 to 10 query objects in one call (`queries: [{query, vertical?, maxResults?, ...}]`). Results above 80,000 characters spill to temporary files under `fullOutputPath` and return compact excerpts inline.
- **`lookup`**: Perform a direct primary-source entity lookup without general SERP noise (`kind`: `package`, `repo`, `paper`, `wiki`, `llms_txt`; `ecosystem`: `npm`, `pypi`, `cargo`, `go`). Use `lookup` when you already know the exact package name, `owner/repo`, DOI/arXiv ID, Wikipedia title, or domain for `/llms.txt`.
- **`engines`**: Inspect registered engines, live circuit states, default licenses, and read-only availability of sibling Webtile tools (`webtile-scrape`, `webtile-focus`, `webtile-track`).

## Complementary Webtile tools (no hard coupling)

`webtile-search` works standalone and requires no other tools. When sibling Webtile tools are installed on your machine, hand off each job to the right tool:

- **`webtile-scrape`**: Fetch full pages as clean Markdown, capture screenshots, or map a site's URLs from `sitemap.xml` and links (`scrape`, `scrape_batch`, `map`). `webtile-search` discovers URLs and returns snippets; pass URLs you want to read in full to `webtile-scrape`.
- **`webtile-focus`**: Query local workspace LSP intelligence (`diagnostics`, `definition`, `references`, `hover`, `symbols`) for files inside the repo you are editing. Use `webtile-search` for external docs and upstream packages, and `webtile-focus` for local workspace symbols and compiler errors.
- **`webtile-track`**: Store and look up codebase bug-pattern memory across agent sessions (`lookup`, `record`, `feedback`, `inspect`, `precheck`).

## Installing other Webtile products

Webtile products share one unified installer:

```sh
curl -fsSL https://webtile.sh/install | sh
```

For non-interactive scripts or agents, pass `--list` or `--products scrape,search --yes`.

## Updates

When a tool result says that an update to `webtile-search` is available, offer it to the user: it brings bug fixes and new features. Update only if they agree, the way the result says.
