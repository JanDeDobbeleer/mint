package mxc

import (
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func fakeTool(t *testing.T, dir, name string) string {
	t.Helper()
	if goruntime.GOOS == "windows" {
		name += ".exe"
	}
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o755))
	resolved, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	return resolved
}

func TestResolveToolFindsBareNameAndGrantsInstallRoot(t *testing.T) {
	root := t.TempDir()
	want := fakeTool(t, filepath.Join(root, "Go", "bin"), "go")
	exe, grants, err := resolveTool("go", filepath.Join(root, "other")+string(os.PathListSeparator)+filepath.Join(root, "Go", "bin"), nil)
	require.NoError(t, err)
	require.Equal(t, want, exe)
	resolvedRoot, err := filepath.EvalSymlinks(filepath.Join(root, "Go"))
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Dir(want), resolvedRoot}, grants)
}

func TestResolveToolGrantsOnlyTheDirectoryOutsideBin(t *testing.T) {
	root := t.TempDir()
	want := fakeTool(t, filepath.Join(root, "tools"), "lint")
	_, grants, err := resolveTool(want, "", nil)
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Dir(want)}, grants)
}

func TestResolveToolIgnoresRelativePathEntries(t *testing.T) {
	root := t.TempDir()
	fakeTool(t, root, "evil")
	t.Chdir(root)
	for _, list := range []string{".", "", "bin", strings.Join([]string{".", "bin"}, string(os.PathListSeparator))} {
		_, _, err := resolveTool("evil", list, nil)
		require.Error(t, err, "PATH %q", list)
	}
}

func TestResolveToolRejectsPathsAndBadNames(t *testing.T) {
	for _, name := range []string{"", "a\x00b", `sub/tool`, `sub\tool`, "..\\tool"} {
		_, _, err := resolveTool(name, t.TempDir(), nil)
		require.Error(t, err, "%q", name)
	}
}

func TestResolveToolRefusesExecutablesInsideDeniedOrWritableRoots(t *testing.T) {
	workspace := t.TempDir()
	fakeTool(t, filepath.Join(workspace, "bin"), "go")
	_, _, err := resolveTool("go", filepath.Join(workspace, "bin"), []string{workspace})
	require.ErrorContains(t, err, "overlaps")
	// The install-root grant (the parent of "bin") would also expose a denied sibling, so it is refused.
	parent := t.TempDir()
	fakeTool(t, filepath.Join(parent, "bin"), "go")
	_, _, err = resolveTool("go", filepath.Join(parent, "bin"), []string{filepath.Join(parent, "secret")})
	require.ErrorContains(t, err, "overlaps")
}

func TestResolveToolRefusesVolumeRoots(t *testing.T) {
	require.True(t, isVolumeRoot(filepath.VolumeName(t.TempDir())+string(filepath.Separator)))
	require.False(t, isVolumeRoot(t.TempDir()))
}

func TestAddGrantsSkipsCoveredPaths(t *testing.T) {
	root := t.TempDir()
	got := addGrants([]string{root}, []string{filepath.Join(root, "bin"), filepath.Join(filepath.Dir(root), "elsewhere")})
	require.Equal(t, []string{root, filepath.Join(filepath.Dir(root), "elsewhere")}, got)
}
