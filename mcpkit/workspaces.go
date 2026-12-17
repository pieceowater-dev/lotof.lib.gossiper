package mcpkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// One access key, every namespace of its person.
//
// A key is made in one namespace, but the person behind it often belongs to several (their own business, a client's,
// a second brand). When Config.Workspaces is set, the key works in all of them:
//   - every tool takes an optional "namespace" argument (the slug of a namespace from list_namespaces); mcpkit adds it
//     to the tools' input schemas and takes it out of the arguments again before the tool sees them, so no tool code
//     changes;
//   - the request is served by the principal of that namespace: the person's owner flag there and, through
//     Config.Enter, their product role there, so a member's rights are those of the namespace, never the key's home;
//   - a namespace the person does not belong to is refused with a message that names list_namespaces;
//   - Config.Infer may name the namespace when the model gave none (Pages finds it from the site id);
//   - the server gets the read tool list_namespaces.
//
// A key bound to one site (Principal.SiteID) keeps working only there: it gets neither the argument nor the tool.

// NamespacesTool is the name of the tool that lists the namespaces a key can work in.
const NamespacesTool = "list_namespaces"

// NamespaceArg is the argument every tool takes when the key works in several namespaces.
const NamespaceArg = "namespace"

// Workspace is one namespace the person behind a key belongs to.
type Workspace struct {
	Slug  string `json:"slug"`
	Title string `json:"title,omitempty"`
	// Owner says the person owns the namespace.
	Owner bool `json:"owner"`
	// Connected says the product of this server is connected there (the service fills it; false when unknown).
	Connected bool `json:"connected"`
	// Current marks the namespace this call works in, Home the one the key was made in (both filled by mcpkit).
	Current bool `json:"current,omitempty"`
	Home    bool `json:"home,omitempty"`
}

const namespaceArgHelp = "Workspace to work in: the slug of a namespace from list_namespaces. Leave it out to work in the key's own workspace."

const workspacesNote = "\n\nWorkspaces: this key works in every workspace (namespace) of the person who connected it, " +
	"with that person's own role in each. list_namespaces lists them; pass namespace=<slug> to any tool to work in another " +
	"workspace (without it the key's own workspace is used)."

// workspacesTTL is how long one person's list of namespaces is reused between calls (a removed member keeps access for
// at most this long; every call that switches namespace would otherwise ask the Hub again).
const workspacesTTL = 30 * time.Second

type cachedWorkspaces struct {
	at   time.Time
	list []Workspace
}

type workspaceCache struct {
	mu sync.Mutex
	m  map[string]cachedWorkspaces
}

func (w *workspaceCache) get(key string, now time.Time) ([]Workspace, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	e, ok := w.m[key]
	if !ok || now.Sub(e.at) > workspacesTTL {
		return nil, false
	}
	return e.list, true
}

func (w *workspaceCache) put(key string, list []Workspace, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.m == nil {
		w.m = map[string]cachedWorkspaces{}
	}
	if len(w.m) > 1000 {
		for k, e := range w.m {
			if now.Sub(e.at) > workspacesTTL {
				delete(w.m, k)
			}
		}
	}
	w.m[key] = cachedWorkspaces{at: now, list: list}
}

// multi says whether this principal may work in other namespaces than its key's.
func (c *Config) multi(p *Principal) bool {
	return c != nil && c.Workspaces != nil && p != nil && p.SiteID == ""
}

// homeOf is the namespace the key was made in.
func (p *Principal) homeOf() string {
	if p.Home != "" {
		return p.Home
	}
	return p.Namespace
}

// Workspaces lists the namespaces the person behind the key belongs to (reused for a few seconds). It fails when the
// server or the key does not work across namespaces.
func (p *Principal) Workspaces(ctx context.Context) ([]Workspace, error) {
	if p == nil || !p.cfg.multi(p) {
		return nil, errors.New("this access key works in one workspace only")
	}
	c := p.cfg
	key := p.TokenID + "|" + p.UserID
	now := time.Now()
	list, ok := c.wsCache.get(key, now)
	if !ok {
		var err error
		if list, err = c.Workspaces(ctx, p); err != nil {
			return nil, fmt.Errorf("could not read your workspaces: %w", GRPCError(err))
		}
		c.wsCache.put(key, list, now)
	}
	out := make([]Workspace, len(list))
	for i, w := range list {
		w.Current, w.Home = w.Slug == p.Namespace, w.Slug == p.homeOf()
		out[i] = w
	}
	return out, nil
}

// In returns the principal of the same key working in another namespace of its person: the namespace, the person's
// owner flag and (through Config.Enter) role there; the key's id, user and scopes stay. The key's own namespace and ""
// return p itself.
func (p *Principal) In(ctx context.Context, slug string) (*Principal, error) {
	slug = strings.TrimSpace(slug)
	if p == nil || slug == "" || slug == p.Namespace {
		return p, nil
	}
	if p.SiteID != "" {
		return nil, errors.New("this access key is limited to one site, so it works only in its own workspace " + p.Namespace)
	}
	list, err := p.Workspaces(ctx)
	if err != nil {
		return nil, err
	}
	for _, w := range list {
		if !strings.EqualFold(w.Slug, slug) {
			continue
		}
		q := &Principal{TokenID: p.TokenID, UserID: p.UserID, Scopes: p.Scopes, Namespace: w.Slug, Owner: w.Owner,
			Home: p.homeOf(), Chosen: slug, cfg: p.cfg}
		if w.Owner {
			q.Role = "OWNER"
		}
		if p.cfg.Enter != nil {
			r, err := p.cfg.Enter(ctx, q, w)
			if err != nil {
				return nil, fmt.Errorf("could not open workspace %s: %w", w.Slug, GRPCError(err))
			}
			if r == nil {
				return nil, fmt.Errorf("your role in workspace %s gives no access to this product", w.Slug)
			}
			// What the key may do never grows with the namespace.
			r.TokenID, r.UserID, r.Scopes, r.SiteID, r.Home, r.Chosen, r.cfg = p.TokenID, p.UserID, p.Scopes, "", p.homeOf(), slug, p.cfg
			q = r
		}
		return q, nil
	}
	return nil, fmt.Errorf("the person who connected this key is not a member of workspace %q: call %s for the workspaces you can use", slug, NamespacesTool)
}

// forRequest picks the principal one HTTP request is served by: the namespace its tool call asks for (or Infer
// names), else the key's own. A namespace that cannot be entered makes every tool call of the request answer why.
func (c *Config) forRequest(ctx context.Context, p *Principal, body []byte) *Principal {
	p.cfg = c
	var msg struct {
		Method string `json:"method"`
		Params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &msg) != nil || msg.Method != "tools/call" {
		return p
	}
	ns, _ := msg.Params.Arguments[NamespaceArg].(string)
	ns = strings.TrimSpace(ns)
	if ns == "" && c.Infer != nil {
		ns = strings.TrimSpace(c.Infer(ctx, p, msg.Params.Name, msg.Params.Arguments))
	}
	q, err := p.In(ctx, ns)
	if err != nil {
		r := *p
		r.refused = err
		return &r
	}
	return q
}

// readBody reads the request body once and puts it back for the MCP handler.
func readBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, nil
}

// addWorkspaces wires one server for a principal that may work across namespaces: list_namespaces, the namespace
// argument on every tool, and the refusal when the request asked for a namespace it cannot enter.
func (c *Config) addWorkspaces(srv *sdk.Server, p *Principal) {
	if p.refused != nil {
		refused := p.refused
		srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
			return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
				if method != "tools/call" {
					return next(ctx, method, req)
				}
				res := &sdk.CallToolResult{}
				res.SetError(refused)
				return res, nil
			}
		})
	}
	if !c.multi(p) {
		return
	}
	srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			switch method {
			case "tools/call":
				if cr, ok := req.(*sdk.CallToolRequest); ok && cr.Params != nil {
					cr.Params.Arguments = withoutNamespace(cr.Params.Arguments)
				}
				return next(ctx, method, req)
			case "tools/list":
				res, err := next(ctx, method, req)
				if lr, ok := res.(*sdk.ListToolsResult); ok && err == nil {
					res = withNamespaceArg(lr)
				}
				return res, err
			}
			return next(ctx, method, req)
		}
	})
	AddTool(srv, p, Read, &sdk.Tool{
		Name:  NamespacesTool,
		Title: "List my workspaces",
		Description: "The workspaces (namespaces) this key can work in: every one the person who connected it belongs to, " +
			"whether they own it, whether this product is connected there, which one this call works in (current) and " +
			"which one the key was made in (home). Pass a slug as the namespace argument of any tool to work there.",
	}, func(ctx context.Context, p *Principal, _ struct{}) (*namespacesOut, error) {
		list, err := p.Workspaces(ctx)
		if err != nil {
			return nil, err
		}
		return &namespacesOut{Current: p.Namespace, Home: p.homeOf(), Namespaces: list}, nil
	})
}

type namespacesOut struct {
	Current    string      `json:"current"`
	Home       string      `json:"home"`
	Namespaces []Workspace `json:"namespaces"`
}

// withoutNamespace takes the namespace argument out of a call's arguments (it was used to pick the principal), so
// the tool's own schema, which does not know it, accepts the rest.
func withoutNamespace(args json.RawMessage) json.RawMessage {
	if len(args) == 0 || !bytes.Contains(args, []byte(`"`+NamespaceArg+`"`)) {
		return args
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(args, &m) != nil {
		return args
	}
	if _, ok := m[NamespaceArg]; !ok {
		return args
	}
	delete(m, NamespaceArg)
	b, err := json.Marshal(m)
	if err != nil {
		return args
	}
	return b
}

// withNamespaceArg returns the tool list with the namespace argument in every input schema. The tools and their
// schemas are shared (cached) objects, so it builds copies instead of changing them.
func withNamespaceArg(lr *sdk.ListToolsResult) *sdk.ListToolsResult {
	out := *lr
	out.Tools = make([]*sdk.Tool, 0, len(lr.Tools))
	for _, t := range lr.Tools {
		if t == nil {
			continue
		}
		nt := *t
		nt.InputSchema = schemaWithNamespace(t.InputSchema)
		out.Tools = append(out.Tools, &nt)
	}
	return &out
}

func schemaWithNamespace(s any) any {
	m := schemaMap(s)
	if m == nil {
		m = map[string]any{"type": "object"}
	}
	props, _ := m["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
	}
	if _, taken := props[NamespaceArg]; !taken {
		props[NamespaceArg] = map[string]any{"type": "string", "description": namespaceArgHelp}
	}
	m["properties"] = props
	return m
}
