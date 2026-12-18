package common

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSSRFProtectionRejectsLiteralPrivateAndReservedIPs(t *testing.T) {
	protection := &SSRFProtection{
		AllowPrivateIp:   false,
		DomainFilterMode: false,
		IpFilterMode:     false,
	}

	tests := []string{
		"127.0.0.1",
		"10.0.0.1",
		"169.254.169.254",
		"fc00::1",
		"::ffff:127.0.0.1",
	}
	for _, host := range tests {
		t.Run(host, func(t *testing.T) {
			require.Error(t, protection.ValidateNetworkTarget(host, 80))
		})
	}
}

func TestSSRFProtectionAllowsPrivateIPWhenExplicitlyEnabled(t *testing.T) {
	protection := &SSRFProtection{
		AllowPrivateIp:   true,
		DomainFilterMode: false,
		IpFilterMode:     false,
	}

	require.NoError(t, protection.ValidateNetworkTarget("10.0.0.1", 80))
}

func TestSSRFProtectionRejectsResolvedPrivateIP(t *testing.T) {
	protection := &SSRFProtection{
		AllowPrivateIp:         false,
		DomainFilterMode:       false,
		IpFilterMode:           false,
		ApplyIPFilterForDomain: true,
	}

	require.NoError(t, protection.ValidateNetworkTarget("example.com", 80))
	require.Error(t, protection.ValidateResolvedIP("example.com", net.ParseIP("169.254.169.254")))
}

func TestNewSSRFProtectionFromFetchSettingParsesPortRanges(t *testing.T) {
	protection, err := NewSSRFProtectionFromFetchSetting(false, false, false, nil, nil, []string{"80", "8000-8001"}, true)
	require.NoError(t, err)

	require.NoError(t, protection.ValidateNetworkTarget("example.com", 8001))
	require.Error(t, protection.ValidateNetworkTarget("example.com", 9000))
}

func TestSSRFProtectionRejectsNonHTTPSchemes(t *testing.T) {
	protection := &SSRFProtection{DomainFilterMode: false, IpFilterMode: false}
	for _, rawURL := range []string{"file:///etc/passwd", "gopher://example.com/", "ftp://example.com/x", "//example.com/x"} {
		require.ErrorIs(t, protection.ValidateURL(rawURL), ErrURLNotAllowed, rawURL)
	}
}

// outboundClientSites are the calls and literals that send a request without
// the SSRF protected client. A new one fails here until it either goes through
// service.GetSSRFProtectedHTTPClient or carries a `// fetch-ok: <reason>`
// comment on its line or the line above.
var (
	outboundHTTPSelectors = []string{"Get", "Head", "Post", "PostForm", "DefaultClient"}
	outboundClientGetters = []string{"GetHttpClient", "GetHttpClientWithProxy", "GetHttpClientWithProxySettings", "NewProxyHttpClient"}
)

func TestOutboundHTTPClientsAreGuardedOrExplained(t *testing.T) {
	root, err := filepath.Abs("..")
	require.NoError(t, err)

	fset := token.NewFileSet()
	var unexplained []string
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			name := entry.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "web" || name == "electron" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return err
		}
		httpName := ""
		for _, imp := range file.Imports {
			if strings.Trim(imp.Path.Value, `"`) != "net/http" {
				continue
			}
			httpName = "http"
			if imp.Name != nil {
				httpName = imp.Name.Name
			}
		}
		explained := map[int]bool{}
		for _, group := range file.Comments {
			for _, comment := range group.List {
				reason, ok := strings.CutPrefix(comment.Text, "// fetch-ok:")
				if ok && strings.TrimSpace(reason) != "" {
					line := fset.Position(comment.Slash).Line
					explained[line] = true
					explained[line+1] = true
				}
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			var label string
			switch n := node.(type) {
			case *ast.SelectorExpr:
				pkg, ok := n.X.(*ast.Ident)
				if ok && httpName != "" && pkg.Name == httpName && slices.Contains(outboundHTTPSelectors, n.Sel.Name) {
					label = "http." + n.Sel.Name
				}
			case *ast.CompositeLit:
				typ, ok := n.Type.(*ast.SelectorExpr)
				if !ok {
					break
				}
				pkg, ok := typ.X.(*ast.Ident)
				if ok && httpName != "" && pkg.Name == httpName && typ.Sel.Name == "Client" {
					label = "http.Client{}"
				}
			case *ast.CallExpr:
				switch fun := n.Fun.(type) {
				case *ast.Ident:
					if slices.Contains(outboundClientGetters, fun.Name) {
						label = fun.Name + "()"
					}
				case *ast.SelectorExpr:
					if slices.Contains(outboundClientGetters, fun.Sel.Name) {
						label = fun.Sel.Name + "()"
					}
				}
			}
			if label == "" {
				return true
			}
			position := fset.Position(node.Pos())
			if !explained[position.Line] {
				rel, _ := filepath.Rel(root, position.Filename)
				unexplained = append(unexplained, fmt.Sprintf("%s:%d %s", rel, position.Line, label))
			}
			return true
		})
		return nil
	})
	require.NoError(t, err)
	require.Empty(t, unexplained, "fetch a user supplied URL through service.GetSSRFProtectedHTTPClient, or add `// fetch-ok: <reason>` for an admin configured or fixed host")
}
