package registry

import (
	"archive/tar"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// maxSymlinkFollows limits symlink resolution depth to break symlink loops.
const maxSymlinkFollows = 40

// Extract writes the image's flattened filesystem to destDir.
// It sends progress messages to the progress channel (non-blocking).
func Extract(img v1.Image, destDir string, progress chan<- string) error {
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return fmt.Errorf("create dest dir: %w", err)
	}

	layers, err := img.Layers()
	if err != nil {
		return err
	}

	for i, layer := range layers {
		sendProgress(progress, fmt.Sprintf("Downloading layer %d/%d …", i+1, len(layers)))
		rc, err := layer.Uncompressed()
		if err != nil {
			return fmt.Errorf("uncompress layer %d: %w", i+1, err)
		}
		sendProgress(progress, fmt.Sprintf("Extracting layer %d/%d …", i+1, len(layers)))
		if err := extractTar(rc, destDir); err != nil {
			rc.Close()
			return fmt.Errorf("extract layer %d: %w", i+1, err)
		}
		rc.Close()
	}

	sendProgress(progress, "Extraction complete.")
	return nil
}

// resolveInRoot resolves rel (a slash-separated path relative to the rootfs
// root) the same way the kernel would resolve it inside a chroot rooted at
// root: symlinks are followed, absolute symlink targets re-anchor to root,
// and ".." at the root stays at the root.
//
// The returned host path is always inside root (or root itself) by
// construction — no lexical check alone can guarantee that, because symlink
// targets are data controlled by the image. ok=false is returned only for
// unresolvable symlink loops.
func resolveInRoot(root, rel string) (string, bool) {
	curRel := "" // cleaned, root-relative, ".."-free, no leading "/"
	rest := strings.Split(filepath.ToSlash(rel), "/")
	follows := 0

	for len(rest) > 0 {
		comp := rest[0]
		rest = rest[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			// chroot semantics: ".." at the root stays at the root. This
			// clamping is what keeps relative symlink targets inside the
			// rootfs.
			curRel = dirSlash(curRel)
			continue
		}

		host := filepath.Join(root, curRel, comp)
		fi, err := os.Lstat(host)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			// Missing component or a real file/dir — nothing to follow.
			curRel = joinSlash(curRel, comp)
			continue
		}

		// Symlink: read its target and re-anchor it.
		target, err := os.Readlink(host)
		if err != nil {
			return "", false
		}
		follows++
		if follows > maxSymlinkFollows {
			return "", false // symlink loop
		}
		if filepath.IsAbs(target) || strings.HasPrefix(target, "/") {
			curRel = "" // absolute: re-anchor to the rootfs root
		} else {
			curRel = dirSlash(curRel)
		}
		rest = append(strings.Split(filepath.ToSlash(target), "/"), rest...)
	}

	return filepath.Join(root, curRel), true
}

// dirSlash returns the parent of a slash-separated relative path
// ("" for top-level components).
func dirSlash(rel string) string {
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		return rel[:i]
	}
	return ""
}

// joinSlash joins a slash-separated relative path and a component.
func joinSlash(rel, comp string) string {
	if rel == "" {
		return comp
	}
	return rel + "/" + comp
}

func extractTar(r io.Reader, destDir string) error {
	root := filepath.Clean(destDir)
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		// Strip leading slashes and clean to prevent naive path traversal.
		name := strings.TrimPrefix(filepath.ToSlash(hdr.Name), "/")
		rel := filepath.ToSlash(filepath.Clean(name))
		if rel == "" || rel == "." {
			continue
		}
		base := path.Base(rel)

		// Opaque whiteout: delete the entire directory.
		if base == ".wh..wh..opq" {
			dir, ok := resolveInRoot(root, path.Dir(rel))
			if !ok || dir == root {
				continue // never delete the rootfs root itself
			}
			os.RemoveAll(dir)
			continue
		}

		// Standard whiteout: delete a specific file/dir.
		if strings.HasPrefix(base, ".wh.") {
			target := strings.TrimPrefix(base, ".wh.")
			dest, ok := resolveInRoot(root, path.Join(path.Dir(rel), target))
			if !ok || dest == root {
				continue
			}
			os.RemoveAll(dest)
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			dest, ok := resolveInRoot(root, rel)
			if !ok {
				continue
			}
			if err := os.MkdirAll(dest, os.FileMode(hdr.Mode)|0111); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			dest, ok := resolveInRoot(root, rel)
			if !ok {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
				return err
			}
			f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)|0200)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			f.Close()
			// os.OpenFile ignores the perm argument when the file already
			// exists (a later layer overwriting an earlier one). Explicitly
			// set the mode so the execute bit from the tar header is preserved.
			if err := os.Chmod(dest, os.FileMode(hdr.Mode)); err != nil {
				return err
			}
		case tar.TypeSymlink:
			// The link itself may point anywhere — at runtime that is the
			// container's own business (targets resolve inside the chroot).
			// We only need the *parent* of the link to resolve inside the
			// rootfs; every future write through this link is constrained
			// by resolveInRoot.
			parent, ok := resolveInRoot(root, path.Dir(rel))
			if !ok {
				continue
			}
			if err := os.MkdirAll(parent, 0755); err != nil {
				return err
			}
			dest := filepath.Join(parent, base)
			os.Remove(dest)
			if err := os.Symlink(hdr.Linkname, dest); err != nil {
				// Non-fatal: broken/unsupported symlinks are common in
				// images; log and continue.
				log.Printf("extract: symlink %s -> %s: %v", dest, hdr.Linkname, err)
			}
		case tar.TypeLink:
			// Hard links: both the target and the link location must
			// resolve inside the rootfs (os.Link follows symlinks).
			linkName := strings.TrimPrefix(filepath.ToSlash(hdr.Linkname), "/")
			linkTarget, ok1 := resolveInRoot(root, filepath.ToSlash(filepath.Clean(linkName)))
			dest, ok2 := resolveInRoot(root, rel)
			if !ok1 || !ok2 || linkTarget == root || dest == root {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
				return err
			}
			os.Remove(dest)
			if err := os.Link(linkTarget, dest); err != nil {
				log.Printf("extract: hard link %s -> %s: %v", dest, linkTarget, err)
			}
		}
	}
	return nil
}
