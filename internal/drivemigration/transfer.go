package drivemigration

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"od2gp/internal/googledrive"
	"od2gp/internal/onedrive"
	"od2gp/internal/staging"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func (e *Engine) stagePath(id int64) string {
	return filepath.Join(e.Directory, "stage-"+strconv.FormatInt(id, 10)+".bin")
}
func (e *Engine) stageKey(id int64) []byte {
	h := hmac.New(sha256.New, e.Store.Key)
	fmt.Fprintf(h, "od2gp-drive-stage-%d", id)
	return h.Sum(nil)
}
func (e *Engine) save(id int64, n *Node) error { return e.Store.Save(id, n.State, n) }
func propertySourceID(id string) string {
	// Google Drive appProperties enforces a 124-byte UTF-8 limit on key+value.
	// "onedrive_id" is 11 bytes; hash longer IDs to stay well below the cap.
	if len("onedrive_id")+len(id) <= 120 {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (e *Engine) metadata(n *Node) googledrive.File {
	mime := n.Source.MimeType
	if mime == "" || strings.HasPrefix(mime, "application/vnd.google-apps.") {
		mime = "application/octet-stream"
	}
	if n.Source.IsDir {
		mime = googledrive.Folder
	}
	parents := []string{n.ParentTarget}
	if n.Source.IsDir && n.Source.Path == "" && n.ParentTarget == "" {
		parents = nil
	} // API defaults a new root to My Drive.
	return googledrive.File{ID: n.TargetID, Name: n.Source.Name, MIME: mime, Parents: parents, Modified: n.Source.ModTime, Properties: map[string]string{"od2gp_job": e.Meta.ID, "onedrive_id": propertySourceID(n.Source.ID)}}
}
func (e *Engine) verify(n *Node, f googledrive.File) error {
	propID := f.Properties["onedrive_id"]
	idMatch := propID == n.Source.ID || propID == propertySourceID(n.Source.ID)
	if f.ID != n.TargetID || f.Name != n.Source.Name || f.Trashed || len(f.Parents) != 1 || f.Properties["od2gp_job"] != e.Meta.ID || !idMatch {
		return errors.New("destination identity/name/parent conflict; intervention required")
	}
	// Learn the actual My Drive parent from our own created folder, not by
	// requesting unrelated root metadata with the limited drive.file scope.
	if n.Source.IsDir && n.Source.Path == "" && n.ParentTarget == "" {
		n.ParentTarget = f.Parents[0]
	}
	if f.Parents[0] != n.ParentTarget {
		return errors.New("destination parent changed; intervention required")
	}
	if n.Source.IsDir {
		if f.MIME != googledrive.Folder {
			return errors.New("destination is not a folder")
		}
		n.Verification = "folder_tree"
		return nil
	}
	if f.Size != n.Source.Size {
		return errors.New("destination size mismatch; intervention required")
	}
	if n.Hash == "" {
		return errors.New("local content hash unavailable; intervention required")
	}
	n.Verification = "metadata_only"
	if f.SHA256 != "" {
		if !strings.EqualFold(f.SHA256, n.Hash) {
			return errors.New("destination checksum mismatch; intervention required")
		}
		n.Verification = "sha256"
	}
	return nil
}
func (e *Engine) transfer(ctx context.Context, id int64, n *Node) error {
	if err := e.gate(ctx); err != nil {
		return err
	}
	freshID := n.TargetID == ""
	if freshID {
		target, err := e.nextTargetID(ctx)
		if err != nil {
			return err
		}
		n.TargetID = target
		if err = e.save(id, n); err != nil {
			return err
		}
	}
	var api *googledrive.Error
	if !freshID {
		f, err := e.Destination.Get(ctx, n.TargetID)
		if err == nil {
			if err = e.verify(n, f); err != nil {
				return err
			}
			return e.complete(id, n)
		}
		if !errors.As(err, &api) || api.Code != 404 {
			return err
		}
	}
	if n.Source.IsDir {
		f, err := e.Destination.CreateFolder(ctx, e.metadata(n))
		if err != nil {
			return err
		}
		if err = e.verify(n, f); err != nil {
			return err
		}
		return e.complete(id, n)
	}
	sourcePath := path.Join(e.Meta.Folder, n.Source.Path)
	fresh, err := e.Source.Stat(ctx, sourcePath)
	if err != nil {
		return err
	}
	if !Same(fresh, n.Source) {
		return errors.New("OneDrive source version changed; replan this item before transfer")
	}
	if n.Hash == "" {
		n.State = "downloading"
		if err = e.save(id, n); err != nil {
			return err
		}
		w, offset, err := staging.Resume(ctx, e.stagePath(id), e.stageKey(id), n.Source.Size)
		if err != nil {
			return err
		}
		written := &countWriter{Writer: w}
		if offset < n.Source.Size {
			if err = e.Source.Read(ctx, sourcePath, offset, written); err != nil {
				w.Abort()
				var restart interface{ RestartDownload() bool }
				if errors.As(err, &restart) && restart.RestartDownload() {
					if removeErr := os.Remove(e.stagePath(id)); removeErr != nil {
						return removeErr
					}
					return &sourceInterrupted{}
				}
				return err
			}
		}
		if written.n != n.Source.Size-offset {
			w.Abort()
			return &sourceInterrupted{}
		}
		n.Hash, err = w.Finish()
		if err != nil {
			return err
		}
		fresh, err = e.Source.Stat(ctx, sourcePath)
		if err != nil {
			return err
		}
		if !Same(fresh, n.Source) {
			return errors.New("OneDrive source changed during download; intervention required")
		}
		n.State = "staged"
		if err = e.save(id, n); err != nil {
			return err
		}
	}
	reader, err := staging.Open(e.stagePath(id), e.stageKey(id), n.Source.Size)
	if err != nil {
		// Recover automatically if the retained staging file was lost or truncated on crash.
		if removeErr := os.Remove(e.stagePath(id)); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return removeErr
		}
		n.Hash = ""
		n.Session = ""
		n.Offset = 0
		n.State = "downloading"
		if saveErr := e.save(id, n); saveErr != nil {
			return saveErr
		}
		return &sourceInterrupted{}
	}
	defer reader.Close()
	if n.Session != "" {
		off, final, err := e.Destination.Query(ctx, n.Session, n.Source.Size)
		if err == nil {
			if final != nil {
				if err = e.verify(n, *final); err != nil {
					return err
				}
				reader.Close()
				return e.complete(id, n)
			}
			if off < 0 || off > n.Source.Size {
				return errors.New("invalid server upload offset")
			}
			n.Offset = off
		} else if errors.As(err, &api) && (api.Code == 404 || api.Code == 410) {
			n.Session = ""
			n.Offset = 0
		} else {
			return err
		}
	}
	if n.Session == "" {
		session, err := e.Destination.Start(ctx, e.metadata(n), n.Source.Size)
		if err != nil {
			return err
		}
		n.Session = session
		n.Offset = 0
	}
	n.State = "uploading"
	if err = e.save(id, n); err != nil {
		return err
	}
	chunkBytes := int64(4 << 20)
	if n.Source.Size > 16<<20 {
		chunkBytes = 16 << 20
	}
	buffer := make([]byte, min(chunkBytes, n.Source.Size))
	for n.Offset < n.Source.Size {
		if err = e.gate(ctx); err != nil {
			return err
		}
		length := min(int64(len(buffer)), n.Source.Size-n.Offset)
		if _, err = reader.ReadAt(buffer[:length], n.Offset); err != nil {
			return err
		}
		started := time.Now()
		next, final, err := e.Destination.Chunk(ctx, n.Session, n.Offset, n.Source.Size, buffer[:length])
		if err != nil {
			return err
		}
		e.latency.Add(int64(time.Since(started)))
		e.requests.Add(1)
		e.sent.Add(length)
		if final != nil {
			if err = e.verify(n, *final); err != nil {
				return err
			}
			reader.Close()
			return e.complete(id, n)
		}
		if next <= n.Offset || next > n.Source.Size {
			return errors.New("Drive upload did not acknowledge a valid chunk")
		}
		n.Offset = next
		if err = e.save(id, n); err != nil {
			return err
		}
	}
	return errors.New("upload ended without confirmed destination file")
}
func (e *Engine) complete(id int64, n *Node) error {
	n.State = "completed"
	n.Reason = ""
	n.Session = ""
	if err := e.save(id, n); err != nil {
		return err
	}
	if err := os.Remove(e.stagePath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("completed file cache cleanup failed: %w", err)
	}
	return nil
}

// Verify rechecks cloud identities and checksums. It does not mark missing items complete.
func (e *Engine) Verify(ctx context.Context) error {
	nodes, err := Load(e.Store)
	if err != nil {
		return err
	}
	expected := map[string]map[string]Node{}
	for _, n := range nodes {
		if n.State == "skipped" {
			continue
		}
		if n.State != "completed" {
			return errors.New("job still contains unresolved items")
		}
		if n.Source.Path == "" {
			f, err := e.Destination.Get(ctx, n.TargetID)
			if err != nil {
				return err
			}
			if err = e.verify(&n, f); err != nil {
				return err
			}
			continue
		}
		if expected[n.ParentTarget] == nil {
			expected[n.ParentTarget] = map[string]Node{}
		}
		expected[n.ParentTarget][n.TargetID] = n
	}
	lister, ok := e.Destination.(interface {
		Children(context.Context, string) ([]googledrive.File, error)
	})
	if !ok {
		return errors.New("destination cannot verify folder membership")
	}
	for _, folder := range nodes {
		if !folder.Source.IsDir || folder.State != "completed" {
			continue
		}
		children, err := lister.Children(ctx, folder.TargetID)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, child := range children {
			n, ok := expected[folder.TargetID][child.ID]
			if !ok || seen[child.ID] {
				return fmt.Errorf("unexpected or repeated destination item in %q", folder.Source.Path)
			}
			if err = e.verify(&n, child); err != nil {
				return fmt.Errorf("verification failed for %q: %w", n.Source.Path, err)
			}
			seen[child.ID] = true
		}
		if len(seen) != len(expected[folder.TargetID]) {
			return fmt.Errorf("destination folder membership changed: %q", folder.Source.Path)
		}
	}
	seen := map[string]bool{}
	err = e.Source.WalkTree(ctx, e.Meta.Folder, func(source onedrive.Item) error {
		if source.OneDrivePackage {
			n, ok := nodes[source.Path]
			if !ok || n.State != "skipped" || n.Reason != SkippedPackage || n.Source.ID != source.ID {
				return fmt.Errorf("source package changed at %q", source.Path)
			}
			return nil
		}
		if !source.IsDir && source.Size == 0 {
			return nil
		}
		n, ok := nodes[source.Path]
		if !ok || n.State != "completed" || source.ID != n.Source.ID || source.IsDir != n.Source.IsDir || source.Name != n.Source.Name || (!source.IsDir && !Same(source, n.Source)) {
			return fmt.Errorf("source tree changed at %q", source.Path)
		}
		if seen[source.Path] {
			return errors.New("source repeated an item during verification")
		}
		seen[source.Path] = true
		return nil
	})
	if err != nil {
		return err
	}
	for p, n := range nodes {
		if p != "" && n.State != "skipped" && !seen[p] {
			return fmt.Errorf("source item disappeared: %q", p)
		}
	}
	return nil
}

type countWriter struct {
	io.Writer
	n int64
}

func (w *countWriter) Write(b []byte) (int, error) {
	n, e := w.Writer.Write(b)
	w.n += int64(n)
	return n, e
}

type sourceInterrupted struct{}

func (*sourceInterrupted) Error() string {
	return "source download incomplete; retrying retained staging"
}
func (*sourceInterrupted) SourceTemporary() bool { return true }
