package policy_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m-mizutani/gt"
	"github.com/m-mizutani/hecatoncheires/pkg/adapter/policy"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/model/authz"
)

func newClient(t *testing.T) interface {
	Query(ctx context.Context, query string, input, out any) error
} {
	t.Helper()
	c, err := policy.New([]string{"testdata/sample.rego"})
	gt.NoError(t, err)
	return c
}

func TestNew_RequiresPath(t *testing.T) {
	_, err := policy.New(nil)
	gt.Error(t, err)
}

func TestNew_InvalidPolicyFailsToCompile(t *testing.T) {
	_, err := policy.New([]string{"testdata/does-not-exist-dir-xyz"})
	// A non-existent path makes opaq's directory walk fail at compile time.
	gt.Error(t, err)
}

func TestQuery_AllowWithMatchingToken(t *testing.T) {
	c := newClient(t)
	req := &authz.HTTPRequest{
		Method: "POST",
		Path:   "/mcp",
		Header: map[string][]string{"Authorization": {"Bearer s3cr3t"}},
	}
	ctx := authz.ContextWithRequest(context.Background(), req)
	in := authz.BuildInput(ctx, map[string]string{"MCP_TOKEN": "s3cr3t"}, &authz.ToolCall{Name: "hecaton_list_workspaces"})

	var result authz.Result
	gt.NoError(t, c.Query(ctx, "data.auth.mcp", in, &result))
	gt.Value(t, result.Allow).Equal(true)
	gt.Value(t, result.User).Equal("U0TESTUSER")
}

func TestQuery_DenyWithWrongToken(t *testing.T) {
	c := newClient(t)
	req := &authz.HTTPRequest{
		Method: "POST",
		Path:   "/mcp",
		Header: map[string][]string{"Authorization": {"Bearer wrong"}},
	}
	ctx := authz.ContextWithRequest(context.Background(), req)
	in := authz.BuildInput(ctx, map[string]string{"MCP_TOKEN": "s3cr3t"}, &authz.ToolCall{Name: "hecaton_list_workspaces"})

	var result authz.Result
	gt.NoError(t, c.Query(ctx, "data.auth.mcp", in, &result))
	gt.Value(t, result.Allow).Equal(false)
	gt.Value(t, result.User).Equal("")
}

func TestQuery_DenyWithoutAuthorizationHeader(t *testing.T) {
	c := newClient(t)
	req := &authz.HTTPRequest{Method: "POST", Path: "/mcp", Header: map[string][]string{}}
	ctx := authz.ContextWithRequest(context.Background(), req)
	in := authz.BuildInput(ctx, map[string]string{"MCP_TOKEN": "s3cr3t"}, &authz.ToolCall{Name: "hecaton_list_cases"})

	var result authz.Result
	gt.NoError(t, c.Query(ctx, "data.auth.mcp", in, &result))
	gt.Value(t, result.Allow).Equal(false)
}

// writePolicies writes each module into its own file under a fresh directory
// and returns the directory.
func writePolicies(t *testing.T, modules ...string) string {
	t.Helper()
	dir := t.TempDir()
	for i, m := range modules {
		path := filepath.Join(dir, "sub", string(rune('a'+i))+".rego")
		gt.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750)).Required()
		gt.NoError(t, os.WriteFile(path, []byte(m), 0o600)).Required()
	}
	return dir
}

func TestReferencedInputs(t *testing.T) {
	cases := map[string]struct {
		modules []string
		reads   map[string]bool
	}{
		"static references only": {
			modules: []string{"package job\n\nrun if {\n\tinput.case.fields.product == \"web\"\n\tinput.job.run_count < 20\n}\n"},
			reads: map[string]bool{
				"channel":                false,
				"case.new_message_count": false,
				"case.fields.product":    true,
				"case":                   true,
				"job.run_count":          true,
			},
		},
		"a reference to a whole object covers its members": {
			modules: []string{"package job\n\nc := input.case\n\nrun if c.new_message_count > 0\n"},
			reads: map[string]bool{
				"channel":                false,
				"case.new_message_count": true,
			},
		},
		"bare input reads everything": {
			modules: []string{"package job\n\nrun if count(input) > 0\n"},
			reads:   map[string]bool{"channel": true, "case.new_message_count": true},
		},
		"a computed key reads everything": {
			modules: []string{"package job\n\nk := \"channel\"\n\nrun if input[k].archived == false\n"},
			reads:   map[string]bool{"channel": true},
		},
		"an import and a second module both count": {
			modules: []string{
				"package job\n\nimport input.channel as ch\n\nrun if not ch.archived\n",
				"package lib\n\nbusy if input.case.new_message_count > 3\n",
			},
			reads: map[string]bool{"channel": true, "case.new_message_count": true, "job": false},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			refs, err := policy.ReferencedInputs([]string{writePolicies(t, tc.modules...)})
			gt.NoError(t, err).Required()
			for path, want := range tc.reads {
				gt.Value(t, refs.Reads(strings.Split(path, ".")...)).Equal(want)
			}
		})
	}
}

func TestReferencedInputs_RejectsAnUnparsableFile(t *testing.T) {
	_, err := policy.ReferencedInputs([]string{writePolicies(t, "package job\n\nrun if {\n")})
	gt.Error(t, err)
}
