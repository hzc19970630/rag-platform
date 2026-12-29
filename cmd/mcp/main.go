// Package main runs a stdio Model Context Protocol server that exposes the
// platform's authorized retrieval, answer, document-status, citation,
// resource and prompt capabilities. It authenticates with an API key and never
// opens a second authorization path: every call is a normal HTTP call with that key.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	configassets "github.com/hzc19970630/rag-platform/config"
	"github.com/hzc19970630/rag-platform/internal/buildinfo"
	"github.com/hzc19970630/rag-platform/internal/contracts/mcptools"
	"github.com/hzc19970630/rag-platform/internal/prompts"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type config struct {
	apiURL                 string
	apiKey                 string
	defaultKnowledgeBaseID string
	promptTemplateDir      string
	timeout                time.Duration
}

func main() {
	logger := log.New(os.Stderr, "rag-mcp ", log.LstdFlags)
	cfg, err := loadConfig()
	if err != nil {
		logger.Fatal(err)
	}
	registry, err := loadPromptRegistry(cfg.promptTemplateDir)
	if err != nil {
		logger.Fatal(err)
	}
	client := newAPIClientWithDefault(cfg.apiURL, cfg.apiKey, cfg.defaultKnowledgeBaseID, cfg.timeout)
	server := newMCPServer(client, registry)
	logger.Printf("starting stdio server api=%s version=%s", cfg.apiURL, buildinfo.Version)
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		logger.Fatalf("mcp server: %v", err)
	}
}

func newMCPServer(client *apiClient, registry *prompts.Registry) *mcp.Server {
	server := mcp.NewServer(
		&mcp.Implementation{Name: "rag-platform", Version: buildinfo.Version},
		&mcp.ServerOptions{
			Capabilities: &mcp.ServerCapabilities{
				Tools:     &mcp.ToolCapabilities{ListChanged: false},
				Resources: &mcp.ResourceCapabilities{},
				Prompts:   &mcp.PromptCapabilities{},
			},
		},
	)
	registerTools(server, client)
	registerResources(server, client)
	registerPrompts(server, client, registry)
	registerToolAllowlistMiddleware(server, client)
	return server
}

func registerToolAllowlistMiddleware(server *mcp.Server, api *apiClient) {
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch method {
			case "tools/list":
				res, err := next(ctx, method, req)
				if err != nil {
					return nil, err
				}
				listRes, ok := res.(*mcp.ListToolsResult)
				if !ok {
					return res, nil
				}
				allowed, err := api.allowedMCPTools(ctx)
				if err != nil {
					return nil, err
				}
				if len(allowed) > 0 {
					filtered := make([]*mcp.Tool, 0, len(listRes.Tools))
					for _, tool := range listRes.Tools {
						if mcptools.AllowsTool(allowed, tool.Name) {
							filtered = append(filtered, tool)
						}
					}
					listRes.Tools = filtered
				}
				return listRes, nil
			case "tools/call":
				callReq, ok := req.(*mcp.CallToolRequest)
				if ok && callReq.Params != nil {
					toolName := strings.TrimSpace(callReq.Params.Name)
					allowed, err := api.isToolAllowed(ctx, toolName)
					if err != nil {
						return &mcp.CallToolResult{
							IsError: true,
							Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
						}, nil
					}
					if !allowed {
						return &mcp.CallToolResult{
							IsError: true,
							Content: []mcp.Content{&mcp.TextContent{
								Text: fmt.Sprintf("rag api 403 forbidden: mcp tool %q is not allowed by this API key", toolName),
							}},
						}, nil
					}
				}
			}
			return next(ctx, method, req)
		}
	})
}

func loadPromptRegistry(dir string) (*prompts.Registry, error) {
	if strings.TrimSpace(dir) != "" {
		return prompts.Load(strings.TrimSpace(dir))
	}
	sub, err := fs.Sub(configassets.PromptTemplates, "prompt_templates")
	if err != nil {
		return nil, err
	}
	return prompts.LoadFS(sub)
}

func loadConfig() (config, error) {
	apiURL := strings.TrimSpace(os.Getenv("RAG_API_URL"))
	if apiURL == "" {
		apiURL = "http://localhost:8082/api/v1"
	}
	apiURL = strings.TrimRight(apiURL, "/")
	if !strings.HasSuffix(apiURL, "/api/v1") {
		apiURL += "/api/v1"
	}
	apiKey := strings.TrimSpace(os.Getenv("RAG_API_KEY"))
	if apiKey == "" {
		return config{}, errors.New("RAG_API_KEY is required; create an API key with chat and knowledge_base:read capabilities")
	}
	timeout := 180 * time.Second
	if raw := strings.TrimSpace(os.Getenv("RAG_MCP_TIMEOUT_SECONDS")); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds <= 0 {
			return config{}, errors.New("RAG_MCP_TIMEOUT_SECONDS must be a positive integer")
		}
		timeout = time.Duration(seconds) * time.Second
	}
	return config{
		apiURL:                 apiURL,
		apiKey:                 apiKey,
		defaultKnowledgeBaseID: strings.TrimSpace(os.Getenv("RAG_DEFAULT_KNOWLEDGE_BASE_ID")),
		promptTemplateDir:      strings.TrimSpace(os.Getenv("RAG_MCP_PROMPT_DIR")),
		timeout:                timeout,
	}, nil
}
