package main

import "encoding/json"

// ---- MCP 2026-07-28 support (stateless requests) ----
//
// Modern clients (claude.ai since late 2026) send their protocol version and
// capabilities in params._meta on every request and call server/discover
// instead of initialize. Results then carry resultType (and list results a
// cache hint). Elicitation is deliberately NOT used for approvals:
// a client hook could answer it without the user.

const modernVersion = "2026-07-28"

type reqMeta struct {
	ProtocolVersion string          `json:"io.modelcontextprotocol/protocolVersion"`
	ClientInfo      json.RawMessage `json:"io.modelcontextprotocol/clientInfo"`
	Capabilities    json.RawMessage `json:"io.modelcontextprotocol/clientCapabilities"`
}

type reqEnvelope struct {
	Meta reqMeta `json:"_meta"`
}

func parseEnvelope(params json.RawMessage) reqEnvelope {
	var e reqEnvelope
	if len(params) > 0 {
		json.Unmarshal(params, &e)
	}
	return e
}

func (e reqEnvelope) modern() bool { return e.Meta.ProtocolVersion >= modernVersion }

// stampModern adds the fields 2026-07-28 requires on results.
func stampModern(result any, method string) any {
	b, err := json.Marshal(result)
	if err != nil {
		return result
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return result
	}
	if _, ok := m["resultType"]; !ok {
		m["resultType"] = "complete"
	}
	switch method {
	case "tools/list", "resources/list", "prompts/list", "server/discover":
		m["ttlMs"] = 0
		m["cacheScope"] = "private"
	}
	meta, _ := m["_meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	meta["io.modelcontextprotocol/serverInfo"] = map[string]any{"name": "phone-terminal", "version": version}
	m["_meta"] = meta
	return m
}

func discoverResult() map[string]any {
	return map[string]any{
		"supportedVersions": append([]string{modernVersion}, supportedProtocols...),
		"capabilities":      map[string]any{"tools": map[string]any{"listChanged": false}},
		"instructions":      serverInstructions,
	}
}
