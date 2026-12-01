package hbmcp

import (
	"context"
	"strings"

	"github.com/honeybadger-io/api-go/apiv3"
	"github.com/honeybadger-io/honeybadger-mcp-server/internal/config"
	"github.com/honeybadger-io/honeybadger-mcp-server/internal/confirmtoken"
	"github.com/honeybadger-io/honeybadger-mcp-server/internal/logging"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// V3ClientFactory builds a v3 client for each request.
type V3ClientFactory func(ctx context.Context) *apiv3.Client

// EffectiveReadOnly decides whether to hide the writing tools from this request.
//
// Three sources, in descending order of authority:
//
//  1. Introspection. The API's own account of what the credential holds, which
//     covers all three credential kinds and is granular.
//  2. OAuth claims, used when introspection was unavailable. A granular (scope
//     version 2) token's JWT names its exact permissions, so any write or create
//     permission keeps the writing tools. A legacy (version 1) token's JWT
//     carries only read/write — the expansion to permissions happens
//     server-side — so only "write" does.
//  3. For an opaque credential with neither, the whole catalog. Hiding the
//     writing tools there would deny an account token writes it legitimately
//     holds: nothing here knows its scopes, and absent knowledge is not absent
//     permission. The API refuses what the credential cannot do, naming the
//     missing scope as it does.
//
// In stdio mode there is no per-request credential, so the startup --read-only
// flag decides.
func EffectiveReadOnly(ctx context.Context, cfg *config.Config) bool {
	if cfg.TransportMode != config.TransportHTTP {
		return cfg.ReadOnly
	}

	if info := TokenInfoFromContext(ctx); info != nil {
		return !grantsAnyWrite(info.Scopes)
	}

	if kind := CredentialKindFromContext(ctx); kind != KindUnknown && !kind.Verifiable() {
		return false
	}

	claims := ClaimsFromContext(ctx)
	if claims == nil {
		return true
	}
	if claims.Granular() {
		return !grantsAnyWrite(claims.Scopes)
	}
	return !claims.HasScope("write")
}

// knownScopes returns the credential's granular permissions when this server
// knows them: from introspection, or else from a granular token's JWT, which
// names them exactly. ok is false when they are unknown — an opaque credential
// without introspection, or a legacy read/write token — and then no tool is
// hidden for want of a permission; the API refuses what the credential lacks.
func knownScopes(ctx context.Context) (scopes []string, ok bool) {
	if info := TokenInfoFromContext(ctx); info != nil {
		return info.Scopes, true
	}
	if claims := ClaimsFromContext(ctx); claims != nil && claims.Granular() {
		return claims.Scopes, true
	}
	return nil, false
}

// grantsAnyWrite reports whether any scope permits writing.
//
// Granular scopes read "faults:write", "checkins:write" and so on, and the legacy
// aliases are the bare words. Matching the suffix keeps this working as the
// catalog grows rather than requiring a list of every writing scope.
func grantsAnyWrite(scopes []string) bool {
	for _, s := range scopes {
		if s == "write" || strings.HasSuffix(s, ":write") || strings.HasSuffix(s, ":create") {
			return true
		}
	}
	return false
}

func filterReadOnlyTools(tools []mcp.Tool) []mcp.Tool {
	var readOnlyTools []mcp.Tool
	for _, tool := range tools {
		if tool.Annotations.ReadOnlyHint != nil && *tool.Annotations.ReadOnlyHint {
			readOnlyTools = append(readOnlyTools, tool)
		}
	}
	return readOnlyTools
}

func NewServer(cfg *config.Config, version string) *server.MCPServer {
	s, _ := NewServerWithCatalog(cfg, version)
	return s
}

// NewServerWithCatalog also returns the full tool catalog (including
// search_tools) so callers like the HTTP landing page can list the
// server's tools without an MCP session.
func NewServerWithCatalog(cfg *config.Config, version string) (*server.MCPServer, []ToolInfo) {
	logger := logging.SetupLogger(cfg.LogLevel)

	hooks := &server.Hooks{}
	hooks.AddOnRegisterSession(func(ctx context.Context, session server.ClientSession) {
		logger.Info("Client session registered", "session_id", session.SessionID())
	})
	hooks.AddOnUnregisterSession(func(ctx context.Context, session server.ClientSession) {
		logger.Info("Client session unregistered", "session_id", session.SessionID())
	})
	hooks.AddOnError(func(ctx context.Context, id any, method mcp.MCPMethod, message any, err error) {
		logger.Error("Error in request", "method", method, "request_id", id, "error", err)
	})
	hooks.AddBeforeAny(func(ctx context.Context, id any, method mcp.MCPMethod, message any) {
		logger.Debug("Processing request", "method", method, "request_id", id)
	})

	serverOptions := []server.ServerOption{
		server.WithToolCapabilities(true),
		// tools/list advertises additionalProperties: false, so schema-aware
		// clients steer away from unknown arguments before the strict check
		// refuses them.
		server.WithStrictInputSchemaDefault(),
		server.WithInstructions(ServerInstructions()),
		server.WithLogging(),
		server.WithRecovery(),
		server.WithHooks(hooks),
	}
	if cfg.ConfirmSecret != "" {
		signer := confirmtoken.New([]byte(cfg.ConfirmSecret))
		serverOptions = append(serverOptions, server.WithToolHandlerMiddleware(func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
			return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return next(withConfirmSigner(ctx, signer), req)
			}
		}))
	}
	serverOptions = append(serverOptions, server.WithToolFilter(func(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
		if EffectiveReadOnly(ctx, cfg) {
			tools = filterReadOnlyTools(tools)
		}

		// Scope filtering needs the credential's actual permissions. Without them
		// every tool stays advertised and the API refuses what the credential
		// cannot do — showing a tool that then fails is better than hiding one the
		// caller was entitled to.
		if scopes, ok := knownScopes(ctx); ok {
			tools = filterByScopes(tools, scopes)
		}
		return tools
	}))

	s := server.NewMCPServer("honeybadger-mcp-server", version, serverOptions...)

	v3ClientFor := newV3ClientFactory(cfg, version)
	r := newToolRegistrar(s, logger)
	RegisterReferenceTools(r, newReferenceFetcher(cfg.InstructionsURL, logger))
	RegisterProjectTools(r, v3ClientFor)
	RegisterFaultTools(r, v3ClientFor)
	RegisterCommentTools(r, v3ClientFor)
	RegisterInsightsTools(r, v3ClientFor)
	RegisterStreamTools(r, v3ClientFor)
	RegisterDashboardTools(r, v3ClientFor)
	RegisterAlarmTools(r, v3ClientFor)
	RegisterCheckInTools(r, v3ClientFor)
	RegisterIntegrationTools(r, v3ClientFor)
	RegisterIngestionKeyTools(r, v3ClientFor)
	RegisterSiteTools(r, v3ClientFor)
	RegisterDeployTools(r, v3ClientFor)
	RegisterUsageTools(r, v3ClientFor)
	registerSearchTool(s, r.catalog, cfg, logger)

	return s, append(r.catalog, searchToolInfo)
}

// UserAgent is the product token this server puts ahead of api-go's in each
// request's User-Agent, so Honeybadger can tell its traffic and version apart.
func UserAgent(version string) string {
	return "honeybadger-mcp-server/" + version
}

// newV3ClientFactory builds the per-request v3 client.
//
// The base client is built once and each request derives from it. apiv3 clients
// are immutable, so WithBearerToken returns a fresh client rather than mutating a
// shared one — which is what keeps one request's credential from reaching
// another's in http mode.
func newV3ClientFactory(cfg *config.Config, version string) V3ClientFactory {
	base := apiv3.NewClient().WithBaseURL(cfg.APIURL).WithUserAgent(UserAgent(version))

	if cfg.TransportMode == config.TransportHTTP {
		return func(ctx context.Context) *apiv3.Client {
			return base.WithBearerToken(AuthTokenFromContext(ctx))
		}
	}

	// v3 accepts only Bearer credentials: a scoped API token (hbu_ or hba_) or an
	// OAuth access token. The personal auth tokens this flag used to carry are
	// rejected outright, so the configured value must now be a scoped token.
	return func(ctx context.Context) *apiv3.Client {
		return base.WithBearerToken(cfg.AuthToken)
	}
}
