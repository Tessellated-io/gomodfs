// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// no FUSE support on Windows

//go:build !windows

package gomodfs

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/tailscale/gomodfs/store/gitstore"
)

var debugFUSE = flag.Bool("debug-fuse", false, "verbose FUSE debugging")

var hitNetwork = flag.Bool("run-network-tests", os.Getenv("CI") == "true", "run network tests")

func TestDeniedPrefixNames(t *testing.T) {
	st := &gitstore.Storage{GitRepo: testGitDir(t)}
	addStopGitStoreCleanup(t, st)
	root := &moduleNameNode{fs: &FS{
		Store:             st,
		Client:            &http.Client{Transport: testDataTransport{}},
		DeniedPrefixNames: []string{"go4.org", "fold.go", "libgcc_s.so.1"},
	}}
	raw := fs.NewNodeFS(root, &fs.Options{})
	lookup := func(parent uint64, name string) uint64 {
		t.Helper()
		var out fuse.EntryOut
		if got := raw.Lookup(nil, &fuse.InHeader{NodeId: parent}, name, &out); got != fuse.OK {
			t.Fatalf("lookup %q: %v", name, got)
		}
		return out.NodeId
	}
	openDir := func(id uint64, want fuse.Status) {
		t.Helper()
		in := &fuse.OpenIn{InHeader: fuse.InHeader{NodeId: id}}
		if got := raw.OpenDir(nil, in, &fuse.OpenOut{}); got != want {
			t.Fatalf("opendir: got %v, want %v", got, want)
		}
	}

	openDir(fuse.FUSE_ROOT_ID, fuse.OK)
	owner := lookup(fuse.FUSE_ROOT_ID, "go4.org")
	openDir(owner, fuse.ENOENT)
	openDir(lookup(owner, "libgcc_s.so.1"), fuse.ENOENT)
	openDir(lookup(owner, "libgcc_s.so.10"), fuse.OK)

	// A denied prefix remains traversable on a cold lookup, and a real file
	// inside the fetched module can have a denied basename.
	mod := lookup(owner, "mem@v0.0.0-20240501181205-ae6ca9944745")
	file := lookup(mod, "fold.go")
	if got := raw.Open(nil, &fuse.OpenIn{InHeader: fuse.InHeader{NodeId: file}}, &fuse.OpenOut{}); got != fuse.OK {
		t.Fatalf("open fold.go: %v", got)
	}
}

func TestFilesystem(t *testing.T) {
	if !*hitNetwork {
		t.Skip("Skipping network tests; set --run-network-tests to run them")
	}

	type testEnv struct {
		*testing.T
		mnt string
	}

	type checker func(t testEnv) error
	pathContents := func(path, want string) checker {
		return func(t testEnv) error {
			got, err := os.ReadFile(filepath.Join(t.mnt, path))
			if err != nil {
				return err
			}
			if string(got) != want {
				return fmt.Errorf("unexpected content for %q: got %q, want %q", path, got, want)
			}
			return nil
		}
	}
	fileSize := func(path string, wantSize int64) checker {
		return func(t testEnv) error {
			fi, err := os.Stat(filepath.Join(t.mnt, path))
			if err != nil {
				return err
			}
			if fi.IsDir() {
				return fmt.Errorf("expected file %q to be a regular file, but it is a directory", path)
			}
			if fi.Size() != wantSize {
				return fmt.Errorf("unexpected size for %q: got %d, want %d", path, fi.Size(), wantSize)
			}
			return nil
		}
	}

	tests := []struct {
		name   string
		checks []checker
	}{
		{
			name: "hit-cache-dir-first",
			checks: []checker{
				pathContents(
					"cache/download/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.mod",
					"module go4.org/mem\n\ngo 1.14\n",
				),
				fileSize(
					"go4.org/mem@v0.0.0-20240501181205-ae6ca9944745/mem.go",
					12195,
				),
			},
		},
		{
			name: "hit-file-dir-first",
			checks: []checker{
				fileSize(
					"go4.org/mem@v0.0.0-20240501181205-ae6ca9944745/mem.go",
					12195,
				),
				pathContents(
					"cache/download/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.mod",
					"module go4.org/mem\n\ngo 1.14\n",
				),
			},
		},
		{
			name: "module-without-slash",
			checks: []checker{
				fileSize(
					"gocloud.dev@v0.20.0/blob/fileblob/example_test.go",
					2137,
				),
			},
		},
		{
			// This test is a regression test for a bug where this repo contains
			// a tree with a "testing" directory and "testing.md" file. Per
			// normal sorting rules, "testing" should come first in the tree
			// object, but git has an undocumented rule that tree entries
			// pointing to trees have an implicit final "/" at the end of their
			// name before sorting happens. Without that, git fsck will fail
			// and git index-pack --strict won't accept the pack file.
			name: "tree-not-sorted-error",
			checks: []checker{
				fileSize(
					"cache/download/google.golang.org/api/@v/v0.57.0.mod",
					661,
				),
			},
		},
		{
			name: "file-with-spaces", // whoops
			checks: []checker{
				fileSize(
					"github.com/docker/cli@v25.0.0+incompatible/cli/command/image/testdata/remove-command-success.Image Deleted and Untagged.golden",
					33,
				),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			goModCacheDir := t.TempDir()
			t.Logf("mount: %v", goModCacheDir)
			gitDir := t.TempDir()

			cmd := exec.Command("git", "init", gitDir)
			cmd.Dir = gitDir
			if err := cmd.Run(); err != nil {
				t.Fatalf("Failed to init git repo: %v", err)
			}

			store := &gitstore.Storage{GitRepo: gitDir}
			mfs := &FS{
				Store:   store,
				Verbose: true,
			}

			root := &moduleNameNode{
				fs: mfs,
			}
			server, err := fs.Mount(goModCacheDir, root, &fs.Options{
				MountOptions: fuse.MountOptions{Debug: *debugFUSE},
			})
			if err != nil {
				if runtime.GOOS == "darwin" && os.Getenv("CI") == "true" {
					t.Skipf("Mount failed on GitHub macOS runners (no FUSE kernel module); skipping test. Got error: %v", err)
				}
				t.Fatalf("Mount: %v", err)
			}
			defer func() {
				err := server.Unmount()
				if err != nil {
					t.Errorf("Unmount error: %v", err)
				}
				if t.Failed() {
					t.Logf("Sleeping for 5m... to allow inspection of %s", goModCacheDir)
					time.Sleep(5 * time.Minute)
				}
			}()
			didWait := make(chan struct{})
			go func() {
				defer close(didWait)
				server.Wait()
			}()

			for i, check := range tt.checks {
				env := testEnv{
					T:   t,
					mnt: goModCacheDir,
					// TODO: stats on HTTP faults
				}
				if err := check(env); err != nil {
					t.Errorf("check[%d]: %v", i, err)
				}
			}
		})
	}
}
