package mcpkit

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type in struct {
	N string `json:"n"`
}
type out struct {
	Got string `json:"got"`
}

func testConfig(res Resolver) *Config {
	return &Config{
		Name: "test", Resolver: res, MetadataURL: "https://x.test/.well-known/oauth-protected-resource",
		Register: func(srv *sdk.Server, p *Principal) {
			AddTool(srv, p, Read, &sdk.Tool{Name: "look", Description: "r"}, func(_ context.Context, _ *Principal, i in) (out, error) { return out{Got: i.N}, nil })
			AddTool(srv, p, Write, &sdk.Tool{Name: "edit", Description: "w"}, func(_ context.Context, _ *Principal, _ in) (out, error) { return out{}, nil })
			AddTool(srv, p, Act, &sdk.Tool{Name: "go_live", Description: "a"}, func(_ context.Context, _ *Principal, _ in) (out, error) {
				return out{}, status.Error(codes.FailedPrecondition, "plain message")
			})
		},
	}
}

func callTool(t *testing.T, c *Config, p *Principal, name string) (string, bool) {
	t.Helper()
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
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: map[string]any{"n": "v"}})
	if err != nil {
		return err.Error(), true
	}
	msg := ""
	for _, c := range res.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			msg += tc.Text
		}
	}
	return msg, res.IsError
}

func TestClassesGateTools(t *testing.T) {
	c := testConfig(nil)
	for _, tc := range []struct {
		scopes map[string]bool
		tool   string
		allow  bool
	}{
		{map[string]bool{}, "look", false},
		{map[string]bool{"read": true}, "look", true},
		{map[string]bool{"read": true}, "edit", false},
		{map[string]bool{"write": true}, "edit", true},
		{map[string]bool{"write": true}, "go_live", false},
		{map[string]bool{"publish": true}, "go_live", true}, // allowed, then the gRPC error is shown plain
	} {
		msg, failed := callTool(t, c, &Principal{Scopes: tc.scopes}, tc.tool)
		denied := failed && strings.Contains(msg, "permission")
		if denied == tc.allow {
			t.Errorf("%v %s: allow=%v got %q", tc.scopes, tc.tool, tc.allow, msg)
		}
	}
	if msg, _ := callTool(t, c, &Principal{Scopes: map[string]bool{"publish": true}}, "go_live"); msg != "plain message" {
		t.Errorf("gRPC status must be shown as its message, got %q", msg)
	}
}

func TestAnnotationsFollowClass(t *testing.T) {
	if !Annotations(Read).ReadOnlyHint || *Annotations(Act).DestructiveHint != true || *Annotations(Write).DestructiveHint != false {
		t.Fatal("annotations do not match the classes")
	}
}

func TestSiteBinding(t *testing.T) {
	if _, err := (&Principal{}).Site(""); err == nil {
		t.Fatal("an unbound key needs an id")
	}
	if id, err := (&Principal{SiteID: "a"}).Site(""); err != nil || id != "a" {
		t.Fatal("a bound key defaults to its site")
	}
	if _, err := (&Principal{SiteID: "a"}).Site("b"); err == nil {
		t.Fatal("a bound key must refuse another site")
	}
}

func TestHandlerAuthentication(t *testing.T) {
	good := &Principal{TokenID: "t", Scopes: map[string]bool{"read": true}}
	unavailable := false
	c := testConfig(ResolverFunc(func(_ context.Context, secret string) (*Principal, error) {
		if unavailable {
			return nil, errors.New("down")
		}
		if secret == "lpt_ok" {
			return good, nil
		}
		return nil, nil
	}))
	c.Guard = NewGuard(3, time.Minute)
	h := c.Handler()
	do := func(auth string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{}`))
		req.RemoteAddr = "9.9.9.9:1"
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := do(""); rec.Code != 401 || !strings.Contains(rec.Header().Get("WWW-Authenticate"), `resource_metadata="https://x.test/.well-known/oauth-protected-resource"`) {
		t.Fatalf("%d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
	unavailable = true
	if rec := do("Bearer lpt_ok"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("resolver down must be 503, got %d", rec.Code)
	}
	unavailable = false
	if do("Bearer lpt_ok").Code == 401 {
		t.Fatal("a valid key must pass")
	}
	for i := 0; i < 3; i++ {
		if do("Bearer lpt_bad").Code != 401 {
			t.Fatal("bad key must be 401")
		}
	}
	if rec := do("Bearer lpt_ok"); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("a guessing address must be blocked, got %d", rec.Code)
	}
}

func TestGuard(t *testing.T) {
	g := NewGuard(5, 5*time.Minute)
	now := time.Now()
	for i := 0; i < 5; i++ {
		g.Fail("1.2.3.4", now)
	}
	if !g.Blocked("1.2.3.4", now) || g.Blocked("5.6.7.8", now) {
		t.Fatal("block must be per address")
	}
	if g.Blocked("1.2.3.4", now.Add(5*time.Minute+time.Second)) {
		t.Fatal("the block must expire")
	}
}

func TestClientAddrTrustsOnlyTheLastHop(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.1.2.3:4444"
	r.Header.Set("X-Forwarded-For", "6.6.6.6, 10.0.0.1")
	if ClientAddr(r) != "10.0.0.1" {
		t.Fatal(ClientAddr(r))
	}
}

func TestClientAddrIgnoresForwardedForFromPublicPeer(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "203.0.113.9:4444"
	r.Header.Set("X-Forwarded-For", "10.0.0.1")
	if ClientAddr(r) != "203.0.113.9" {
		t.Fatal(ClientAddr(r))
	}
}

func TestCatalogListsTheRegisteredTools(t *testing.T) {
	c := testConfig(ResolverFunc(func(context.Context, string) (*Principal, error) { return nil, nil }))
	cat, err := c.Catalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, tl := range cat.Tools {
		got[tl.Name] = tl.Class
	}
	if got["look"] != "read" || got["edit"] != "write" || got["go_live"] != "publish" {
		t.Fatalf("the catalog must list every tool with its class, got %v", got)
	}
	if cat.Tools[0].Class != "read" {
		t.Fatalf("read tools come first, got %v", cat.Tools)
	}
}

func TestCatalogHandlerIsPublicJSON(t *testing.T) {
	c := testConfig(ResolverFunc(func(context.Context, string) (*Principal, error) { return nil, nil }))
	rec := httptest.NewRecorder()
	c.CatalogHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/mcp/tools", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"look"`) {
		t.Fatalf("expected the public catalog without a key, got %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	c.CatalogHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp/tools", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("only GET is served, got %d", rec.Code)
	}
}

func TestAnnotationsAndTitleForDirectories(t *testing.T) {
	if got := HumanTitle("get_publish_overview"); got != "Get publish overview" {
		t.Fatalf("title %q", got)
	}
	for _, c := range []Class{Read, Write, Act} {
		a := Annotations(c)
		if a.DestructiveHint == nil || a.OpenWorldHint == nil {
			t.Fatalf("class %s: destructiveHint and openWorldHint must be explicit", c)
		}
	}
	if classOf(Annotations(Read)) != string(Read) || classOf(Annotations(Write)) != string(Write) || classOf(Annotations(Act)) != string(Act) {
		t.Fatal("classOf must read every class back")
	}
}

func TestPanicInToolDoesNotEndTheProcess(t *testing.T) {
	c := &Config{Name: "test", Resolver: ResolverFunc(func(context.Context, string) (*Principal, error) { return nil, nil }),
		Register: func(srv *sdk.Server, p *Principal) {
			AddTool(srv, p, Read, &sdk.Tool{Name: "boom", Description: "r"}, func(_ context.Context, _ *Principal, _ in) (out, error) {
				panic("missing operation context")
			})
		},
	}
	msg, isErr := callTool(t, c, &Principal{Scopes: map[string]bool{"read": true}}, "boom")
	if !isErr || !strings.Contains(msg, "internal error in boom") {
		t.Fatalf("a panic must come back as an error result, got %q (isError=%v)", msg, isErr)
	}
}

func TestDescribeServerTellsWhatTheKeyMayDo(t *testing.T) {
	c := testConfig(nil)
	c.Instructions, c.Guide = "how to use", "long manual"
	p := &Principal{TokenID: "k", Namespace: "ns", Scopes: map[string]bool{"read": true}}
	d, err := c.Describe(context.Background(), p, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if d.Instructions != "how to use" || d.Guide != "long manual" || len(d.Tools) != 3 || d.Counts["read"] != 1 {
		t.Fatalf("describe must carry the guide and every tool but itself, got %+v", d)
	}
	allowed := map[string]bool{}
	for _, tl := range d.Tools {
		allowed[tl.Name] = tl.Allowed
		if tl.InputSchema != nil {
			t.Fatalf("schemas only on request, got %v", tl.InputSchema)
		}
	}
	if !allowed["look"] || allowed["edit"] || allowed["go_live"] {
		t.Fatalf("allowed must follow the key's scopes, got %v", allowed)
	}
	one, err := c.Describe(context.Background(), p, "edit", true)
	if err != nil || len(one.Tools) != 1 || one.Tools[0].InputSchema["properties"].(map[string]any)["n"] == nil {
		t.Fatalf("tool=edit must return its schema, got %+v %v", one, err)
	}
	ct, st := sdk.NewInMemoryTransports()
	ctx := context.Background()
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
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: DescribeTool, Arguments: map[string]any{}})
	if err != nil || res.IsError || !strings.Contains(res.Content[0].(*sdk.TextContent).Text, "go_live") {
		t.Fatalf("describe_server must be callable with a read key, got %+v %v", res, err)
	}
}

func TestHandlerGuardCountsIPv6ByPrefix(t *testing.T) {
	c := testConfig(ResolverFunc(func(context.Context, string) (*Principal, error) { return nil, nil }))
	c.Guard = NewGuard(3, time.Minute)
	h := c.Handler()
	do := func(remote string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{}`))
		req.RemoteAddr = remote
		req.Header.Set("Authorization", "Bearer lpt_bad")
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	// Three failures from three addresses of one /64 block the whole prefix.
	for i, addr := range []string{"[2001:db8:5:6::1]:1", "[2001:db8:5:6::2]:1", "[2001:db8:5:6::3]:1"} {
		if code := do(addr); code != 401 {
			t.Fatalf("failure %d: %d", i, code)
		}
	}
	if code := do("[2001:db8:5:6::99]:1"); code != http.StatusTooManyRequests {
		t.Fatalf("a fresh address from the same /64 must be blocked too, got %d", code)
	}
	if code := do("[2001:db8:5:7::1]:1"); code != 401 {
		t.Fatalf("another /64 is not blocked, got %d", code)
	}
}
