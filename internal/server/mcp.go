package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/echohuhu/colab-studio/internal/backend"
	"github.com/echohuhu/colab-studio/internal/types"
)

type mcpToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

var mcpTools = []mcpToolDef{
	{
		Name:        "colab_get_overview",
		Description: "Inspect Google Colab accounts (subscription tier Free/Pro/Pro+, Compute Unit balance, hourly burn rate, eligible GPUs), active sessions, tunnels, and deployed model runs.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	},
	{
		Name:        "colab_provision_session",
		Description: "Provision a new Google Colab runtime with GPU/TPU targeting, min VRAM retry (e.g. skip 40GB A100 when 80GB is needed), and VM-side cost-guard auto-stop watchdog.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":              map[string]any{"type": "string", "description": "Optional session name"},
				"account_id":        map[string]any{"type": "string", "description": "Optional saved account ID"},
				"accelerator":       map[string]any{"type": "string", "enum": []string{"NONE", "T4", "L4", "G4", "A100", "H100", "V5E1", "V6E1"}, "default": "A100"},
				"high_mem":          map[string]any{"type": "boolean", "default": false},
				"min_vram_mib":      map[string]any{"type": "number", "default": 0, "description": "e.g. 70000 to retry until an 80GB A100 is allocated"},
				"auto_stop_minutes": map[string]any{"type": "number", "default": 120},
				"idle_stop_minutes": map[string]any{"type": "number", "default": 30},
			},
		},
	},
	{
		Name:        "colab_stop_session",
		Description: "Stop a Colab session (or an untracked [?] orphan endpoint) immediately to terminate Compute Unit billing.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session_name": map[string]any{"type": "string"},
				"endpoint":     map[string]any{"type": "string"},
				"account_id":   map[string]any{"type": "string"},
			},
		},
	},
	{
		Name:        "colab_execute_code",
		Description: "Execute Python code on an active Colab session via the hybrid Colab CLI / Hosted MCP transport and return stdout/stderr.",
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"session_name", "code"},
			"properties": map[string]any{
				"session_name": map[string]any{"type": "string"},
				"code":         map[string]any{"type": "string"},
				"timeout_s":    map[string]any{"type": "number", "default": 60},
			},
		},
	},
	{
		Name:        "colab_deploy_model",
		Description: "Deploy a model or app plugin (llama-cpp, ollama, vllm, comfyui) onto an existing or newly provisioned Colab GPU session, automatically matching quantisation to VRAM and opening a local 127.0.0.1 tunnel.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"plugin_id":    map[string]any{"type": "string", "enum": []string{"llama-cpp", "ollama", "vllm", "comfyui"}, "default": "llama-cpp"},
				"repo":         map[string]any{"type": "string", "default": "JonathanColetti/Qwen3.8-27B-Uncensored-GGUF", "description": "Hugging Face repo for llama-cpp, or model id"},
				"quant":        map[string]any{"type": "string", "default": "auto"},
				"session_name": map[string]any{"type": "string", "description": "Optional existing session name; provisions a new guarded GPU if omitted"},
				"accelerator":  map[string]any{"type": "string", "enum": []string{"T4", "L4", "A100", "H100"}, "default": "A100"},
				"min_vram_mib": map[string]any{"type": "number", "default": 0},
				"port":         map[string]any{"type": "number", "default": 8000},
			},
		},
	},
}

func argString(args map[string]any, key, def string) string {
	if s, ok := args[key].(string); ok && s != "" {
		return s
	}
	return def
}

func argInt(args map[string]any, key string, def int) int {
	if v, ok := args[key].(float64); ok {
		return int(v)
	}
	return def
}

func argBool(args map[string]any, key string, def bool) bool {
	if v, ok := args[key].(bool); ok {
		return v
	}
	return def
}

func mountMCPRoutes(mux *http.ServeMux, b *backend.RealBackend) {
	toolNames := make([]string, len(mcpTools))
	for i, t := range mcpTools {
		toolNames[i] = t.Name
	}

	handleGet := func(w http.ResponseWriter, _ *http.Request) {
		jsonResponse(w, http.StatusOK, map[string]any{
			"name":      "colab-studio",
			"version":   "0.1.0",
			"transport": "streamable-http",
			"endpoint":  "/mcp",
			"tools":     toolNames,
		})
	}

	handlePost := func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
		if err != nil {
			jsonResponse(w, http.StatusBadRequest, map[string]any{
				"jsonrpc": "2.0",
				"id":      nil,
				"error":   map[string]any{"code": -32700, "message": "Parse error"},
			})
			return
		}
		var req struct {
			JSONRPC string         `json:"jsonrpc"`
			ID      any            `json:"id"`
			Method  string         `json:"method"`
			Params  map[string]any `json:"params"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			jsonResponse(w, http.StatusBadRequest, map[string]any{
				"jsonrpc": "2.0",
				"id":      nil,
				"error":   map[string]any{"code": -32700, "message": "Parse error"},
			})
			return
		}

		reply := func(result any) {
			jsonResponse(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  result,
			})
		}
		rpcErr := func(code int, msg string) {
			jsonResponse(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": code, "message": msg},
			})
		}

		switch req.Method {
		case "initialize":
			reply(map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "colab-studio", "version": "0.1.0"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusNoContent)
		case "ping":
			reply(map[string]any{})
		case "tools/list":
			reply(map[string]any{"tools": mcpTools})
		case "tools/call":
			name, _ := req.Params["name"].(string)
			args, _ := req.Params["arguments"].(map[string]any)
			if args == nil {
				args = map[string]any{}
			}

			var payload any
			var callErr error

			switch name {
			case "colab_get_overview":
				snap := b.GetStateSnapshot()
				shortRuns := make([]map[string]any, 0, len(snap.Runs))
				for _, r := range snap.Runs {
					shortRuns = append(shortRuns, map[string]any{
						"runId":       r.RunID,
						"pluginId":    r.PluginID,
						"sessionName": r.SessionName,
						"state":       r.State,
						"stage":       r.Stage,
						"message":     r.Message,
						"outputs":     r.Outputs,
						"endpoints":   r.Endpoints,
					})
				}
				payload = map[string]any{
					"mode":            snap.Mode,
					"activeAccountId": snap.ActiveAccountID,
					"accounts":        snap.Accounts,
					"sessions":        snap.Sessions,
					"localTunnels":    snap.LocalTunnels,
					"publicTunnels":   snap.PublicTunnels,
					"runs":            shortRuns,
					"costGuardAlerts": snap.CostGuardAlerts,
				}
			case "colab_provision_session":
				payload, callErr = b.ProvisionSession(types.ProvisionSpec{
					Name:            argString(args, "name", ""),
					AccountID:       argString(args, "account_id", ""),
					Accelerator:     types.Accelerator(argString(args, "accelerator", "A100")),
					HighMem:         argBool(args, "high_mem", false),
					MinVramMib:      argInt(args, "min_vram_mib", 0),
					MaxAttempts:     4,
					AutoStopMinutes: argInt(args, "auto_stop_minutes", 120),
					IdleStopMinutes: argInt(args, "idle_stop_minutes", 30),
				})
			case "colab_stop_session":
				var snap types.AppStateSnapshot
				snap, callErr = b.StopSession(
					argString(args, "session_name", ""),
					argString(args, "endpoint", ""),
					argString(args, "account_id", ""),
				)
				if callErr == nil {
					payload = map[string]any{"ok": true, "remainingSessions": len(snap.Sessions)}
				}
			case "colab_execute_code":
				var res any
				res, callErr = b.ExecuteCodeOnSession(
					argString(args, "session_name", ""),
					argString(args, "code", ""),
					argInt(args, "timeout_s", 60),
				)
				payload = res
			case "colab_deploy_model":
				pluginID := argString(args, "plugin_id", "llama-cpp")
				repo := argString(args, "repo", "JonathanColetti/Qwen3.8-27B-Uncensored-GGUF")
				var inputs map[string]any
				switch pluginID {
				case "llama-cpp":
					inputs = map[string]any{
						"repo":  repo,
						"quant": argString(args, "quant", "auto"),
						"port":  argInt(args, "port", 8000),
					}
				case "ollama":
					modelRef := repo
					if !containsColon(repo) {
						modelRef = "hf.co/" + repo + ":Q4_K_M"
					}
					inputs = map[string]any{
						"model": modelRef,
						"port":  argInt(args, "port", 11434),
					}
				case "vllm":
					inputs = map[string]any{
						"model": repo,
						"port":  argInt(args, "port", 8000),
					}
				default:
					inputs = map[string]any{
						"port": argInt(args, "port", 8188),
					}
				}
				acc := types.Accelerator(argString(args, "accelerator", "A100"))
				mv := argInt(args, "min_vram_mib", 0)
				autoFwd := true
				payload, callErr = b.StartRun(types.RunStartRequest{
					PluginID:         pluginID,
					SessionName:      argString(args, "session_name", ""),
					Provision:        &types.ProvisionPatch{Accelerator: &acc, MinVramMib: &mv},
					Inputs:           inputs,
					AutoForwardLocal: &autoFwd,
				})
			default:
				rpcErr(-32601, fmt.Sprintf("Unknown tool: %s", name))
				return
			}

			if callErr != nil {
				reply(map[string]any{
					"isError": true,
					"content": []map[string]any{
						{"type": "text", "text": callErr.Error()},
					},
				})
				return
			}

			pretty, _ := json.MarshalIndent(payload, "", "  ")
			reply(map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": string(pretty)},
				},
			})
		default:
			rpcErr(-32601, fmt.Sprintf("Method not found: %s", req.Method))
		}
	}

	mux.HandleFunc("GET /mcp", handleGet)
	mux.HandleFunc("GET /mcp/", handleGet)
	mux.HandleFunc("POST /mcp", handlePost)
	mux.HandleFunc("POST /mcp/", handlePost)
}

func containsColon(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == ':' {
			return true
		}
	}
	return false
}
