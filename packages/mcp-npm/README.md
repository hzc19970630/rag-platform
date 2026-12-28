# @rag-platform/mcp

Zero-dependency `npx` wrapper for the `rag-mcp` stdio MCP server binary.

```bash
RAG_API_URL=http://localhost:8082/api/v1 RAG_API_KEY=rk_... npx -y @rag-platform/mcp
```

- Automatically downloads the matching GitHub Release binary for Linux/macOS/Windows (`amd64`/`arm64`) and verifies its digest against `SHA256SUMS`.
- Set `RAG_MCP_BINARY` to run a local binary directly in air-gapped environments.
- Never stores `RAG_API_KEY` on disk.
