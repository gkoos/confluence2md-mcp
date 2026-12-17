# The Eris Platform

Tools that together form a local-first knowledge pipeline — from raw sources to AI-queryable search.

## Overview

| Tool | Role |
|------|------|
| [`confluence2md`](https://github.com/gkoos/confluence2md) | Crawls Confluence and exports pages as local Markdown files |
| [`eris`](https://github.com/gkoos/eris) | Indexes `confluence2md` exports, folders of Markdown/text files and PDF/Office/RTF documents into a searchable SQLite database |
| [`eris-mcp`](https://github.com/gkoos/eris-mcp) | Serves the index to AI clients through seven MCP tools: `eris.search`, `eris.stats`, `eris.facets`, `eris.list_spaces`, `eris.list_sources`, `eris.get_document` and `eris.get_section`, each also registered under its bare name (`search`, `stats`, `facets`, `list_spaces`, `list_sources`, `get_document`, `get_section`) |

## Architecture

![Platform diagram](platform.svg)

## Data Flow

### 1. Collect — `confluence2md`, folders and documents

`confluence2md` authenticates to Confluence via the REST API, fetches pages and attachments, converts HTML to Markdown, and writes one `.md` file per page with stable filenames and deterministic YAML front matter. It produces a `metadata.json` link graph and an `index.md` start page.

Content does not have to come from Confluence: any folder of Markdown or text files is indexed as a `files` source, and PDF, Word, OpenDocument, PowerPoint, Excel and RTF documents are read by the built-in extractors.

### 2. Index — `eris`

Reads one or more sources, chunks each document, computes vector embeddings, builds FTS tables, and stores everything in a single local SQLite file. Supports lexical (BM25), vector (cosine), and hybrid retrieval. Can also be used as a Go library via its public `indexerapi` package.

### 3. Serve — `eris-mcp`

Wraps `eris` as a stdio MCP server and exposes seven tools to any MCP-compatible AI client (VS Code Copilot, Claude Code, OpenAI Codex, etc.), each under an `eris.*` name and a bare alias:

| Tool | Returns |
|------|---------|
| `eris.search` | Ranked chunks or one result per page, with score metadata, `canonicalUrl` and optional facet counts, narrowed by the metadata filters (`spaceKey`, `spaces`, `sources`, `host`, `author`, `createdBy`, `modifiedBy`, `pageId`, `fromDate`/`toDate`, `depthMin`/`depthMax`, `seedOnly`, `hasAttachments`, `updatedSince`) and by per-call embedding overrides. |
| `eris.stats` | The index summary: size, crawl freshness, metadata coverage and the stored embedding identity. |
| `eris.facets` | Document counts per space, author and source for a query, without result rows. |
| `eris.list_spaces` | The space keys the index holds, so a client can scope a search without knowing them in advance. |
| `eris.list_sources` | The sources the index holds with type, document and chunk counts, so a client can scope a search by source. |
| `eris.get_document` | A stored document's full text and its sections. |
| `eris.get_section` | One whole section of a document. |

The server accepts any index that writes schema version 3 — the schema written since v1.5.0 — so a server or indexer upgrade within that range does not force a rebuild; a database written by an older indexer is refused with a message naming the rebuild command. It resolves its embedding provider from `ERIS_EMBEDDING_*` variables and the `config.yaml` named by `ERIS_CONFIG` (variables win, a call can override both), so it must resolve the same identity the index was built with — a mismatch is reported as an actionable error instead of degrading silently to text-only scores, and `mode: "lexical"` works without any embedding configuration.

## Quick Start

```bash
# 1. Crawl your Confluence space (optional — folders and documents work without it)
confluence2md --config config.yaml

# 2. Build the search index
eris index ./output

# 3. Point the MCP server at the index and configure your AI client
#    ERIS_DB=/absolute/path/to/eris.db
#    (see eris-mcp README for VS Code / Claude Code setup)
```

## Repository Links

- [confluence2md](https://github.com/gkoos/confluence2md) — crawler and converter
- [eris](https://github.com/gkoos/eris) — hybrid search indexer
- [eris-mcp](https://github.com/gkoos/eris-mcp) — MCP server for AI clients
