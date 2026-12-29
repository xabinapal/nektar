package integration_test

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const module = "github.com/dvzrio/nektar/"

func TestImportBoundaries(t *testing.T) {
	production := []string{"simulator", "github.com/osrg/gobgp"}
	aws := []string{"github.com/aws/aws-sdk-go", "github.com/aws/aws-sdk-go-v2", "github.com/aws/smithy-go"}
	controller := []string{"internal/controller", "internal/allocator", "internal/aws/tgwconnect", "internal/cilium"}
	host := []string{"internal/agent", "github.com/vishvananda/netlink"}
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			direct, deps := linuxDependencies(t, arch)
			check := func(tree map[string][]string, pkg string, forbidden []string) {
				t.Helper()
				imports, ok := tree[pkg]
				if !ok {
					t.Errorf("missing package %s", pkg)
				}
				for _, dep := range imports {
					for _, root := range forbidden {
						if within(dep, root) {
							t.Errorf("%s depends on %s", pkg, dep)
						}
					}
				}
			}

			for pkg := range direct {
				if pkg != "internal/aws/tgwconnect" {
					check(direct, pkg, aws)
				}
			}
			check(deps, "internal/services", slices.Concat(aws, host, controller))
			check(deps, "internal/cilium", slices.Concat(aws, host, []string{"internal/controller", "internal/aws/tgwconnect"}))
			check(direct, "internal/controller", []string{"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"})
			check(deps, "cmd/controller", slices.Concat(production, host))
			check(deps, "cmd/agent", slices.Concat(production, aws, controller))
		})
	}
}

func within(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+"/")
}

// Use the same build constraints as the images. Go's Deps includes indirect
// imports, so sharing a package cannot hide a forbidden dependency.
func linuxDependencies(t *testing.T, arch string) (map[string][]string, map[string][]string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-f",
		`{{if not .DepOnly}}{{.ImportPath}} {{join .Imports " "}} | {{join .Deps " "}}{{end}}`, "./...")
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
	cmd.Stderr = os.Stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	direct, deps := make(map[string][]string), make(map[string][]string)
	for line := range strings.Lines(string(output)) {
		fields := strings.Fields(line)
		for i, path := range fields {
			fields[i] = strings.TrimPrefix(path, module)
		}
		sep := slices.Index(fields, "|")
		direct[fields[0]] = fields[1:sep]
		deps[fields[0]] = fields[sep+1:]
	}
	return direct, deps
}
