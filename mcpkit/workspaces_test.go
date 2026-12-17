package mcpkit

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type seen struct {
	Namespace string `json:"namespace"`
	Role      string `json:"role"`
	Owner     bool   `json:"owner"`
	Home      string `json:"home"`
	N         string `json:"n"`
}

// wsConfig is a server whose one tool reports the principal it ran as. The person belongs to "home" (the key's),
// "theirs" (owner) and "client" (member, role from Enter).
func wsConfig(calls *int) *Config {
	c := &Config{
		Name: "test",
		Register: func(srv *sdk.Server, p *Principal) {
			AddTool(srv, p, Write, &sdk.Tool{Name: "whoami"}, func(_ context.Context, p *Principal, i in) (seen, error) {
				return seen{Namespace: p.Namespace, Role: p.Role, Owner: p.Owner, Home: p.Home, N: i.N}, nil
			})
		},
		Workspaces: func(_ context.Context, p *Principal) ([]Workspace, error) {
			*calls++
			if p.UserID != "u1" {
				return nil, errors.New("unknown user")
			}
			return []Workspace{{Slug: "home", Owner: false}, {Slug: "theirs", Owner: true, Connected: true}, {Slug: "client", Title: "Client"}}, nil
		},
		Enter: func(_ context.Context, p *Principal, w Workspace) (*Principal, error) {
			if !p.Owner {
				p.Role = "EDITOR@" + w.Slug
			}
			p.Scopes = map[string]bool{"publish": true} // must not widen the key
			return p, nil
		},
	}
	return c
}

func keyOf() *Principal {
	return &Principal{TokenID: "k1", UserID: "u1", Namespace: "home", Role: "MEMBER", Scopes: map[string]bool{"read": true, "write": true}}
}

func callJSON(t *testing.T, c *Config, p *Principal, name string, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	p = c.forRequest(context.Background(), p, body)
	ct, st := sdk.NewInMemoryTransports()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ss, err := c.NewServer(p).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	text := ""
	for _, cn := range res.Content {
		if tc, ok := cn.(*sdk.TextContent); ok {
			text += tc.Text
		}
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(text), &out)
	return out, text, res.IsError
}

func TestNamespaceArgumentSwitchesThePrincipal(t *testing.T) {
	calls := 0
	c := wsConfig(&calls)
	out, text, isErr := callJSON(t, c, keyOf(), "whoami", map[string]any{"n": "x", "namespace": "client"})
	if isErr {
		t.Fatalf("a member's namespace must open: %s", text)
	}
	if out["namespace"] != "client" || out["role"] != "EDITOR@client" || out["owner"] != false || out["home"] != "home" || out["n"] != "x" {
		t.Fatalf("the tool must run as the person in that namespace with the other arguments intact, got %v", out)
	}
	out, text, _ = callJSON(t, c, keyOf(), "whoami", map[string]any{"n": "", "namespace": "theirs"})
	if out["namespace"] != "theirs" || out["owner"] != true || out["role"] != "OWNER" {
		t.Fatalf("an owned namespace gives the owner flag, got %v %s", out, text)
	}
	out, _, _ = callJSON(t, c, keyOf(), "whoami", map[string]any{"n": ""})
	if out["namespace"] != "home" || out["role"] != "MEMBER" || out["home"] != "" {
		t.Fatalf("no argument keeps the key's own namespace, got %v", out)
	}
	if calls != 1 {
		t.Fatalf("the list of namespaces must be reused between calls of one key, asked %d times", calls)
	}
}

func TestNamespaceSwitchNeverWidensTheKey(t *testing.T) {
	calls := 0
	c := wsConfig(&calls)
	p := keyOf()
	p.cfg = c
	q, err := p.In(context.Background(), "client")
	if err != nil {
		t.Fatal(err)
	}
	if q.Scopes["publish"] || !q.Scopes["write"] || q.TokenID != "k1" || q.UserID != "u1" {
		t.Fatalf("scopes, key and user stay the key's whatever Enter returns, got %+v", q)
	}
}

func TestForeignNamespaceIsRefused(t *testing.T) {
	calls := 0
	c := wsConfig(&calls)
	_, text, isErr := callJSON(t, c, keyOf(), "whoami", map[string]any{"n": "", "namespace": "stranger"})
	if !isErr || !strings.Contains(text, "not a member of workspace \"stranger\"") || !strings.Contains(text, NamespacesTool) {
		t.Fatalf("a namespace the person is not in must be refused with a pointer to list_namespaces, got %q", text)
	}
}

func TestSiteBoundKeyStaysHome(t *testing.T) {
	calls := 0
	c := wsConfig(&calls)
	p := keyOf()
	p.SiteID = "s1"
	if _, err := p.In(context.Background(), "client"); err == nil {
		t.Fatal("a key bound to one site must not enter other namespaces")
	}
	ct, st := sdk.NewInMemoryTransports()
	ctx := context.Background()
	ss, _ := c.NewServer(p).Connect(ctx, st, nil)
	defer ss.Close()
	cs, _ := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx, ct, nil)
	defer cs.Close()
	res, err := cs.ListTools(ctx, &sdk.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range res.Tools {
		if tl.Name == NamespacesTool {
			t.Fatal("a site-bound key gets no list_namespaces")
		}
		if props, _ := schemaMap(tl.InputSchema)["properties"].(map[string]any); props[NamespaceArg] != nil {
			t.Fatalf("a site-bound key gets no namespace argument, %s has it", tl.Name)
		}
	}
}

func TestToolListCarriesTheNamespaceArgument(t *testing.T) {
	calls := 0
	c := wsConfig(&calls)
	p := keyOf()
	ct, st := sdk.NewInMemoryTransports()
	ctx := context.Background()
	ss, _ := c.NewServer(p).Connect(ctx, st, nil)
	defer ss.Close()
	cs, _ := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx, ct, nil)
	defer cs.Close()
	res, err := cs.ListTools(ctx, &sdk.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tl := range res.Tools {
		names[tl.Name] = true
		props, _ := schemaMap(tl.InputSchema)["properties"].(map[string]any)
		if props[NamespaceArg] == nil {
			t.Fatalf("%s must take the namespace argument", tl.Name)
		}
		if tl.Name == "whoami" && props["n"] == nil {
			t.Fatal("the tool's own arguments must stay")
		}
	}
	if !names[NamespacesTool] || !names[DescribeTool] {
		t.Fatalf("list_namespaces and describe_server must be there, got %v", names)
	}
	if !strings.Contains(cs.InitializeResult().Instructions, "list_namespaces") {
		t.Fatal("the instructions must tell the model about workspaces")
	}
	// The shared schema of the tool must not have been changed in place.
	again, _ := cs.ListTools(ctx, &sdk.ListToolsParams{})
	if len(again.Tools) != len(res.Tools) {
		t.Fatal("listing twice must give the same tools")
	}
}

func TestListNamespacesMarksCurrentAndHome(t *testing.T) {
	calls := 0
	c := wsConfig(&calls)
	out, text, isErr := callJSON(t, c, keyOf(), NamespacesTool, map[string]any{"namespace": "theirs"})
	if isErr {
		t.Fatal(text)
	}
	if out["current"] != "theirs" || out["home"] != "home" {
		t.Fatalf("got %v", out)
	}
	flags := map[string]string{}
	for _, raw := range out["namespaces"].([]any) {
		w := raw.(map[string]any)
		f := ""
		if w["current"] == true {
			f += "C"
		}
		if w["home"] == true {
			f += "H"
		}
		flags[w["slug"].(string)] = f
	}
	if flags["theirs"] != "C" || flags["home"] != "H" || flags["client"] != "" {
		t.Fatalf("current and home must be marked, got %v", flags)
	}
}

func TestInferPicksTheNamespaceWhenNoneGiven(t *testing.T) {
	calls := 0
	c := wsConfig(&calls)
	c.Infer = func(_ context.Context, _ *Principal, tool string, args map[string]any) string {
		if tool == "whoami" && args["n"] == "site-of-client" {
			return "client"
		}
		return ""
	}
	out, _, _ := callJSON(t, c, keyOf(), "whoami", map[string]any{"n": "site-of-client"})
	if out["namespace"] != "client" {
		t.Fatalf("Infer must pick the namespace, got %v", out)
	}
	out, _, _ = callJSON(t, c, keyOf(), "whoami", map[string]any{"n": "site-of-client", "namespace": "theirs"})
	if out["namespace"] != "theirs" {
		t.Fatalf("an explicit namespace wins over Infer, got %v", out)
	}
}

func TestHandlerSwitchesOverHTTP(t *testing.T) {
	calls := 0
	c := wsConfig(&calls)
	c.Resolver = ResolverFunc(func(_ context.Context, secret string) (*Principal, error) {
		if secret == "lpt_ok" {
			return keyOf(), nil
		}
		return nil, nil
	})
	h := c.Handler()
	post := func(body string) string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer lpt_ok")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.RemoteAddr = "10.0.0.1:1"
		h.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	if got := post(init); !strings.Contains(got, "list_namespaces") {
		t.Fatalf("initialize must carry the workspaces note, got %s", got)
	}
	got := post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"whoami","arguments":{"n":"v","namespace":"client"}}}`)
	if !strings.Contains(got, `\"namespace\":\"client\"`) && !strings.Contains(got, `"namespace":"client"`) {
		t.Fatalf("the call must run in the namespace it asked for, got %s", got)
	}
}
