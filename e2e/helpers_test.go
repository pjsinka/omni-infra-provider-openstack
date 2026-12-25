// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

//go:build e2e

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blang/semver/v4"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/cosi-project/runtime/pkg/state/impl/namespaced"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
)

// randomSuffix returns 8 lowercase hex characters, unique enough to isolate
// one e2e run's Omni/OpenStack resources from any other run's leftovers.
func randomSuffix() (string, error) {
	b := make([]byte, 4)

	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("reading random bytes: %w", err)
	}

	return hex.EncodeToString(b), nil
}

// nameReplacer builds the single-pass replacer for the testdata templates.
// Order matters: the most specific names must come first so that
// "omni-e2e-mc" and "omni-e2e-control-planes" are not consumed by the bare
// "omni-e2e" cluster-name rule.
//
// Naming contract (validated in Runs 16-22):
//   - cluster id:      omni-e2e-<suffix>
//   - machineclass id: omni-e2e-mc-<suffix>
//   - machineset id:   omni-e2e-<suffix>-control-planes (Run 19: Omni
//     requires <cluster>-control-planes for a control plane machine set)
//   - security group:  e2e-sg-<suffix>
func nameReplacer(clusterName, mcName, msName, sgName, talosVersion, kubernetesVersion string) *strings.Replacer {
	return strings.NewReplacer(
		"omni-e2e-mc", mcName,
		"omni-e2e-control-planes", msName,
		"omni-e2e", clusterName,
		"e2e-sg", sgName,
		"__TALOS_VERSION__", talosVersion,
		"__KUBERNETES_VERSION__", kubernetesVersion,
	)
}

// renderTemplate reads a testdata template and applies the replacer. It
// returns the rendered content; writeTemp persists it for omnictl apply.
func renderTemplate(t *testing.T, src string, r *strings.Replacer) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("testdata", src))
	if err != nil {
		t.Fatalf("reading template %s: %v", src, err)
	}

	return r.Replace(string(raw))
}

// writeTemp writes content to a file in t.TempDir() and returns its path.
func writeTemp(t *testing.T, name, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writing %s: %v", name, err)
	}

	return path
}

// selectVersion picks the version id to use from the ids an Omni instance
// reports. Stable (no prerelease) versions are preferred over prereleases;
// within the preference group the maximum semver wins. Non-semver ids are
// ignored. It returns the original id string (Omni validates version
// strings against its own list, so the exact reported id must be used).
func selectVersion(ids []string) (string, error) {
	var (
		best, bestStable     semver.Version
		bestID, bestStableID string
		haveAny, haveStable  bool
	)

	for _, id := range ids {
		v, err := semver.ParseTolerant(id)
		if err != nil {
			continue
		}

		if !haveAny || v.GT(best) {
			best, bestID, haveAny = v, id, true
		}

		if len(v.Pre) == 0 && (!haveStable || v.GT(bestStable)) {
			bestStable, bestStableID, haveStable = v, id, true
		}
	}

	switch {
	case haveStable:
		return bestStableID, nil
	case haveAny:
		return bestID, nil
	default:
		return "", fmt.Errorf("no parseable versions in %d ids", len(ids))
	}
}

// intersect returns the elements of a that also appear in b, preserving a's
// order.
func intersect(a, b []string) []string {
	inB := make(map[string]struct{}, len(b))

	for _, s := range b {
		inB[s] = struct{}{}
	}

	var out []string

	for _, s := range a {
		if _, ok := inB[s]; ok {
			out = append(out, s)
		}
	}

	return out
}

func TestSelectVersion(t *testing.T) {
	tests := []struct {
		name string
		ids  []string
		want string
	}{
		{
			name: "stable preferred over newer prerelease",
			ids:  []string{"v1.9.0", "v1.10.5", "v1.11.0-beta.1"},
			want: "v1.10.5",
		},
		{
			name: "max stable overall",
			ids:  []string{"v1.33.0", "v1.34.0", "v1.32.9"},
			want: "v1.34.0",
		},
		{
			name: "falls back to max prerelease when no stable exists",
			ids:  []string{"v1.34.0-beta.1", "v1.34.0-beta.2"},
			want: "v1.34.0-beta.2",
		},
		{
			name: "ignores non-semver ids",
			ids:  []string{"latest", "v1.33.0", "v1.34.0"},
			want: "v1.34.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := selectVersion(tt.ids)
			if err != nil {
				t.Fatalf("selectVersion(%v) failed: %v", tt.ids, err)
			}

			if got != tt.want {
				t.Errorf("selectVersion(%v) = %q, want %q", tt.ids, got, tt.want)
			}
		})
	}

	if _, err := selectVersion(nil); err == nil {
		t.Error("selectVersion(nil) should error, got nil")
	}

	if _, err := selectVersion([]string{"latest", "nightly"}); err == nil {
		t.Error("selectVersion with only non-semver ids should error, got nil")
	}
}

func TestSelectOmniVersions(t *testing.T) {
	ctx := context.Background()

	// buildState creates an in-memory Omni state with one Talos version
	// (1.14.8) carrying the given compatibility list and one Kubernetes
	// version resource per id.
	buildState := func(t *testing.T, compat, kubernetesIDs []string) state.State {
		t.Helper()

		st := state.WrapCore(namespaced.NewState(inmem.Build))

		talos := omni.NewTalosVersion("1.14.8")
		talos.TypedSpec().Value.CompatibleKubernetesVersions = compat

		if err := st.Create(ctx, talos); err != nil {
			t.Fatalf("creating talos version: %v", err)
		}

		for _, id := range kubernetesIDs {
			if err := st.Create(ctx, omni.NewKubernetesVersion(id)); err != nil {
				t.Fatalf("creating kubernetes version %s: %v", id, err)
			}
		}

		return st
	}

	t.Run("kubernetes version respects talos compatibility", func(t *testing.T) {
		// Run 42 pin: the feed listed kubernetes 1.38.0 before any Talos
		// version supported it; the reported maximum must not be picked
		// blindly.
		st := buildState(t, []string{"1.32.0", "1.36.8", "1.37.4"}, []string{"1.36.8", "1.37.4", "1.38.0"})

		talosVersion, kubernetesVersion, err := selectOmniVersions(ctx, st)
		if err != nil {
			t.Fatalf("selectOmniVersions failed: %v", err)
		}

		if talosVersion != "1.14.8" || kubernetesVersion != "1.37.4" {
			t.Errorf("selectOmniVersions = talos %s kubernetes %s, want talos 1.14.8 kubernetes 1.37.4", talosVersion, kubernetesVersion)
		}
	})

	t.Run("empty intersection errors", func(t *testing.T) {
		st := buildState(t, []string{"1.30.0"}, []string{"1.38.0"})

		if _, _, err := selectOmniVersions(ctx, st); err == nil {
			t.Error("selectOmniVersions with no compatible kubernetes version should error, got nil")
		}
	})

	t.Run("skips talos versions flagged unsupported", func(t *testing.T) {
		// Run 50 pin: Omni v1.14.0 listed talos 1.15.0 but flagged it
		// unsupported; selecting it made cluster apply fail with
		// "talos version 1.15.0 is not supported by this Omni release".
		st := state.WrapCore(namespaced.NewState(inmem.Build))

		supported := omni.NewTalosVersion("1.14.8")
		supported.TypedSpec().Value.CompatibleKubernetesVersions = []string{"1.36.8", "1.37.4"}

		listed := omni.NewTalosVersion("1.15.0")
		listed.TypedSpec().Value.Unsupported = true
		listed.TypedSpec().Value.CompatibleKubernetesVersions = []string{"1.38.0"}

		for _, talos := range []*omni.TalosVersion{supported, listed} {
			if err := st.Create(ctx, talos); err != nil {
				t.Fatalf("creating talos version %s: %v", talos.Metadata().ID(), err)
			}
		}

		for _, id := range []string{"1.37.4", "1.38.0"} {
			if err := st.Create(ctx, omni.NewKubernetesVersion(id)); err != nil {
				t.Fatalf("creating kubernetes version %s: %v", id, err)
			}
		}

		talosVersion, kubernetesVersion, err := selectOmniVersions(ctx, st)
		if err != nil {
			t.Fatalf("selectOmniVersions failed: %v", err)
		}

		if talosVersion != "1.14.8" || kubernetesVersion != "1.37.4" {
			t.Errorf("selectOmniVersions = talos %s kubernetes %s, want talos 1.14.8 kubernetes 1.37.4", talosVersion, kubernetesVersion)
		}
	})
}

func TestRenderTemplates(t *testing.T) {
	const (
		suffix            = "ab12cd"
		talosVersion      = "v9.9.9"
		kubernetesVersion = "v1.2.3"
	)

	clusterName := "omni-e2e-" + suffix
	mcName := "omni-e2e-mc-" + suffix
	msName := clusterName + "-control-planes"
	sgName := "e2e-sg-" + suffix

	r := nameReplacer(clusterName, mcName, msName, sgName, talosVersion, kubernetesVersion)

	tests := []struct {
		src     string
		content []string
	}{
		{
			src: "cluster.template.yaml",
			content: []string{
				"id: omni-e2e-ab12cd",
				"talosversion: v9.9.9",
				"kubernetesversion: v1.2.3",
			},
		},
		{
			src: "machineclass.yaml",
			content: []string{
				"id: omni-e2e-mc-ab12cd",
				"security_groups: [e2e-sg-ab12cd]",
			},
		},
		{
			src: "machineset.yaml",
			content: []string{
				// Run 19: machine set id must be <cluster>-control-planes.
				"id: omni-e2e-ab12cd-control-planes",
				// Run 16: cluster label must reference the cluster id.
				"omni.sidero.dev/cluster: omni-e2e-ab12cd",
				// Run 18: role label must be present (empty value).
				"omni.sidero.dev/role-controlplane:",
				// Allocation must reference the suffixed machineclass.
				"name: omni-e2e-mc-ab12cd",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.src, func(t *testing.T) {
			rendered := renderTemplate(t, tt.src, r)

			if strings.Contains(rendered, "__TALOS_VERSION__") || strings.Contains(rendered, "__KUBERNETES_VERSION__") {
				t.Errorf("%s: version placeholder not replaced", tt.src)
			}

			for _, want := range tt.content {
				if !strings.Contains(rendered, want) {
					t.Errorf("%s: missing %q in rendered template", tt.src, want)
				}
			}
		})
	}
}

func TestWriteTemp(t *testing.T) {
	path := writeTemp(t, "cluster.yaml", "metadata:\n    id: test\n")

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading back %s: %v", path, err)
	}

	if string(got) != "metadata:\n    id: test\n" {
		t.Errorf("writeTemp content mismatch: %q", string(got))
	}
}
