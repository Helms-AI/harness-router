// Package mcp exposes the router's typed operations over MCP stdio in-process.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/Helms-AI/harness-router/internal/config"
	"github.com/Helms-AI/harness-router/internal/ops"
	"github.com/Helms-AI/mcp-kit-go/guards"
)

type object = map[string]any

type tool struct {
	name, group, verb, description string
	schema                         object
	write, network                 bool
}

func record(properties object, required ...string) object {
	s := object{"type": "object", "additionalProperties": false, "properties": properties}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func array(items object, max int) object {
	return object{"type": "array", "items": items, "maxItems": max}
}
func enumeration(values ...string) object { return object{"type": "string", "enum": values} }

func catalog() []tool {
	str := object{"type": "string"}
	scope := enumeration("global", "workspace")
	scope["description"] = "Defaults to global. Workspace means this server's launch directory."
	revision := object{"type": "string", "description": "Revision from a fresh configuration snapshot."}
	candidate := record(object{"model": str, "preference": str}, "model")
	workType := record(object{"id": str, "name": str, "description": str, "capability": enumeration("text.generate", "image.generate"),
		"enabled": object{"type": "boolean"}, "positive_examples": array(str, 8), "negative_examples": array(str, 8), "candidates": array(candidate, 8)},
		"id", "name", "description", "capability", "enabled", "candidates")
	works := array(workType, 32)
	model := record(object{"provider": enumeration("saved", "local", "subq", "systemone"), "model": str, "id": str, "url": str}, "provider")
	models := array(model, config.MaxDecisionModels)
	models["minItems"] = 1
	policy := record(object{"decision_models": models, "work_type_margin": object{"type": "number", "minimum": 0, "maximum": 1},
		"min_confidence":      object{"type": "number", "minimum": 0, "maximum": 1},
		"decision_timeout_ms": object{"type": "integer", "minimum": 1, "maximum": config.MaxDecisionTimeoutMS}},
		"decision_models", "min_confidence", "decision_timeout_ms")
	change := record(object{"scope": scope, "revision": revision, "work_types": works, "rules": config.RuleCommandSchema("apply")["properties"].(map[string]any)["rules"],
		"reset_work_types": object{"type": "boolean", "const": true}, "decision_policy": policy}, "revision")
	// Claude tool definitions require a plain top-level object. The operation
	// dispatcher enforces the exclusive alternatives for all clients.
	change["description"] = "Provide the base revision and proposed changes. The CLI validates all references and applies the final policy atomically."
	try := record(object{"scope": scope, "revision": revision, "work_types": works, "prompt": str, "harness": str}, "prompt")
	try["description"] = "A draft work_types array requires its base revision."
	verify := record(object{"scope": enumeration("global"), "revision": revision, "decision_policy": policy}, "revision", "decision_policy")
	return append([]tool{
		{"get_config", "config", "get", "Read effective work types, candidate models, decision policy and revision for the selected scope.", record(object{"scope": scope}), false, false},
		{"preview_changes", "config", "preview", "Validate one proposed configuration change against its base revision and show its impact. This uses local configuration only.", change, false, false},
		{"apply_changes", "config", "apply", "Apply one reviewed work-type or decision-policy change against its base revision. A decision-policy update may probe its configured providers.", change, true, true},
		{"try_prompt", "config", "try", "Try a sample prompt against the saved configuration or draft work types. An eligible remote decision provider may receive the prompt. Generation and image jobs are disabled.", try, false, true},
		{"verify_decision_model", "config", "verify", "Verify a proposed global decision policy using synthetic requests against its selected providers. Credentials are supplied by the local router.", verify, false, true},
		{"get_rules", "rules", "get", "Read the ordered routing rules visible to this scope, their targets and base revision.", config.RuleCommandSchema("get"), false, false},
		{"rule_schema", "rules", "schema", "Read the CLI schema for routing-rule commands and the supported selectors.", config.RuleCommandSchema("schema"), false, false},
		{"preview_rules", "rules", "preview", "Validate an ordered rule draft and optionally try a sample prompt deterministically, with no provider request.", config.RuleCommandSchema("preview"), false, false},
		{"apply_rules", "rules", "apply", "Save the reviewed ordered rules against their base revision. Existing tier chains are preserved.", config.RuleCommandSchema("apply"), true, false},
		{"reset_rules", "rules", "reset", "Reset the selected rule scope against its base revision. Review its current rules and scope before resetting.", config.RuleCommandSchema("reset"), true, false},
	}, operationTools()...)
}

func (t tool) definition() object {
	return object{"name": t.name, "description": t.description, "inputSchema": t.schema,
		"annotations": object{"readOnlyHint": !t.write, "destructiveHint": t.write, "openWorldHint": t.network}}
}

// ToolDescriptors projects the MCP tool catalog into mcp-kit-go guard descriptors.
func ToolDescriptors() []guards.ToolDescriptor {
	tools := catalog()
	out := make([]guards.ToolDescriptor, 0, len(tools))
	for _, t := range tools {
		desc := strings.TrimSpace(t.description)
		if t.write && !strings.HasPrefix(desc, guards.WriteDescriptionPrefix) {
			desc = guards.WriteDescriptionPrefix + " " + desc
		}
		out = append(out, guards.ToolDescriptor{
			Name:        t.name,
			Description: desc,
			Write:       t.write,
			CLIPath:     []string{t.group, t.verb},
		})
	}
	return out
}

// ValidateCatalogInvariants validates every registered MCP tool against mcp-kit-go guards.
func ValidateCatalogInvariants() error {
	return guards.ValidateToolInvariants("", ToolDescriptors())
}

const maxReply = 4 << 20

type boundedOutput struct {
	buf      bytes.Buffer
	overflow bool
}

func (w *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > maxReply-w.buf.Len() {
		w.overflow = true
		return 0, errors.New("CLI output exceeds MCP response limit")
	}
	return w.buf.Write(p)
}

func toolError(message string) object {
	return object{"content": []object{{"type": "text", "text": message}}, "isError": true}
}

type launchDir struct {
	path     string
	identity os.FileInfo
}

func (d launchDir) matches() bool {
	resolved, err := filepath.EvalSymlinks(d.path)
	if err != nil || resolved != d.path {
		return false
	}
	info, err := os.Stat(d.path)
	return err == nil && os.SameFile(d.identity, info)
}

func (t tool) call(ctx context.Context, exec ops.Executor, cwd launchDir, args json.RawMessage) object {
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if len(args) > config.MaxRuleCommandBytes {
		return toolError("Tool input exceeds 1 MiB.")
	}
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.UseNumber()
	if !accepts(t.schema, decoder) {
		return toolError("Tool arguments do not match the input schema. Check required fields, types and unknown or duplicate keys.")
	}
	if !cwd.matches() {
		return toolError("The MCP launch directory changed. Reopen the server from the intended workspace.")
	}
	var output boundedOutput
	err := exec.Execute(ctx, ops.Request{
		Group:     t.group,
		Verb:      t.verb,
		Cwd:       cwd.path,
		Arguments: args,
	}, &output)
	if ctx.Err() != nil {
		return toolError("The CLI request was cancelled.")
	}
	if output.overflow {
		return toolError("The CLI response exceeded the maximum size.")
	}
	raw := bytes.TrimSpace(output.buf.Bytes())
	// Only the operation's public JSON result crosses into the harness.
	// Internal diagnostics may contain user paths, private drafts or credentials.
	if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) {
		return toolError("The router CLI did not return a valid JSON response.")
	}
	var compact bytes.Buffer
	_ = json.Compact(&compact, raw)
	return object{"content": []object{{"type": "text", "text": compact.String()}},
		"structuredContent": json.RawMessage(raw), "isError": err != nil}
}

// Reject foreign fields before passing any data into an operation handler.
// The handler remains authoritative for value limits, selector semantics and revisions.
func accepts(s object, d *json.Decoder) bool {
	item, err := d.Token()
	if err != nil {
		return false
	}
	switch s["type"] {
	case "object":
		if item != json.Delim('{') {
			return false
		}
		properties, _ := s["properties"].(object)
		seen := map[string]bool{}
		for d.More() {
			k, err := d.Token()
			name, ok := k.(string)
			child, known := properties[name].(object)
			if err != nil || !ok || !known || seen[name] || !accepts(child, d) {
				return false
			}
			seen[name] = true
		}
		required, _ := s["required"].([]string)
		for _, name := range required {
			if !seen[name] {
				return false
			}
		}
		end, err := d.Token()
		return err == nil && end == json.Delim('}')
	case "array":
		if item != json.Delim('[') {
			return false
		}
		child, _ := s["items"].(object)
		for d.More() {
			if !accepts(child, d) {
				return false
			}
		}
		end, err := d.Token()
		return err == nil && end == json.Delim(']')
	case "string":
		_, ok := item.(string)
		return ok
	case "boolean":
		_, ok := item.(bool)
		return ok
	case "integer":
		n, ok := item.(json.Number)
		if !ok {
			return false
		}
		_, err := n.Int64()
		return err == nil
	case "number":
		_, ok := item.(json.Number)
		return ok
	default:
		return false
	}
}

func toolByName(tools []tool, name string) *tool {
	for i := range tools {
		if tools[i].name == name {
			return &tools[i]
		}
	}
	return nil
}

func validVersion(v string) bool {
	return v == "2025-11-25" || v == "2025-06-18" || v == "2025-03-26" || v == "2024-11-05"
}

func textID(raw json.RawMessage) string { return strings.TrimSpace(string(raw)) }
