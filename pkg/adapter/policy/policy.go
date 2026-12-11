// Package policy adapts the opaq Rego engine to the interfaces.PolicyClient
// port. Policies are compiled once at construction from local .rego files
// (recursively discovered under the given paths) and the resulting client is
// safe for concurrent Query calls, so a single instance is shared across all
// requests.
package policy

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/m-mizutani/goerr/v2"
	"github.com/m-mizutani/hecatoncheires/pkg/domain/interfaces"
	"github.com/m-mizutani/hecatoncheires/pkg/utils/logging"
	"github.com/m-mizutani/opaq"
	"github.com/open-policy-agent/opa/v1/ast"
)

// client wraps an opaq.Client behind the PolicyClient port.
type client struct {
	opaq *opaq.Client
}

// New compiles the Rego policy files found under filePaths (each path may be a
// file or a directory; directories are walked recursively for .rego files)
// and returns a PolicyClient. Compilation happens here so a malformed policy
// fails loudly at startup rather than on the first request. At least one path
// must be supplied.
func New(filePaths []string) (interfaces.PolicyClient, error) {
	if len(filePaths) == 0 {
		return nil, goerr.New("at least one policy path is required")
	}

	c, err := opaq.New(
		opaq.Files(filePaths...),
		opaq.WithLogger(logging.Default()),
	)
	if err != nil {
		return nil, goerr.Wrap(err, "failed to compile Rego policy", goerr.V("paths", filePaths))
	}

	return &client{opaq: c}, nil
}

// Query evaluates the Rego query against input and decodes the result into
// out. The opaq client logs the input at debug level through the project
// logger, so the Authorization header and the env allow-list are redacted by
// the logger's masq configuration. We therefore do not attach input to the
// error context here.
func (c *client) Query(ctx context.Context, query string, input, out any) error {
	if err := c.opaq.Query(ctx, query, input, out); err != nil {
		return goerr.Wrap(err, "failed to evaluate Rego query", goerr.V("query", query))
	}
	return nil
}

// InputRefs records which parts of `input` a set of Rego modules refers to.
type InputRefs struct {
	// all is set when some reference names `input` as a whole, or picks a
	// member of it by a computed key: any part may then be read.
	all bool
	// paths holds each reference's static prefix below `input`, one segment
	// per element ("case", "fields", ...).
	paths [][]string
}

// Reads reports whether a policy can read the input value at path (segments
// below `input`). It answers true when a reference names the value, a part of
// it, or a value containing it.
func (r *InputRefs) Reads(path ...string) bool {
	if r.all {
		return true
	}
	for _, ref := range r.paths {
		n := min(len(ref), len(path))
		match := true
		for i := 0; i < n; i++ {
			if ref[i] != path[i] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// ReferencedInputs parses the Rego files found under filePaths — discovered
// the way New discovers them — and records every reference they make to
// `input`. It lets a caller skip building the parts of an input no policy
// can read.
func ReferencedInputs(filePaths []string) (*InputRefs, error) {
	refs := &InputRefs{}
	for _, root := range filePaths {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || filepath.Ext(path) != ".rego" {
				return nil
			}
			src, err := os.ReadFile(filepath.Clean(path)) // #nosec G304 -- operator-supplied policy path, the same files New compiles
			if err != nil {
				return goerr.Wrap(err, "read policy file", goerr.V("path", path))
			}
			// The zero RegoVersion is what opaq.New compiles with (no
			// WithRegoVersion is passed), so both resolve to
			// ast.DefaultRegoVersion and accept the same syntax.
			mod, err := ast.ParseModuleWithOpts(path, string(src), ast.ParserOptions{})
			if err != nil {
				return goerr.Wrap(err, "parse policy file", goerr.V("path", path))
			}
			ast.WalkRefs(mod, func(ref ast.Ref) bool {
				refs.add(ref)
				return false
			})
			return nil
		})
		if err != nil {
			return nil, goerr.Wrap(err, "walk policy path", goerr.V("path", root))
		}
	}
	return refs, nil
}

// add records ref when it starts at `input`.
func (r *InputRefs) add(ref ast.Ref) {
	if len(ref) == 0 || !ref[0].Equal(ast.InputRootDocument) {
		return
	}
	segs := make([]string, 0, len(ref)-1)
	for _, t := range ref[1:] {
		s, ok := t.Value.(ast.String)
		if !ok {
			break
		}
		segs = append(segs, string(s))
	}
	if len(segs) == 0 {
		r.all = true
		return
	}
	r.paths = append(r.paths, segs)
}
