package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudsoda/go-smb2"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

type smbShareInfo struct {
	Name    string
	Comment string
}

// uncPath is a parsed SMB UNC path: \\Host, \\Host\Share, or \\Host\Share\Rel.
type uncPath struct {
	Host  string
	Share string
	Rel   string
	Full  string
}

func parseUNCPath(raw string) (uncPath, bool) {
	p := strings.TrimSpace(raw)
	if !strings.HasPrefix(p, `\\`) {
		return uncPath{}, false
	}
	rest := strings.ReplaceAll(p[2:], "/", `\`)
	parts := strings.Split(rest, `\`)
	var clean []string
	for _, s := range parts {
		if s != "" {
			clean = append(clean, s)
		}
	}
	if len(clean) == 0 {
		return uncPath{}, false
	}
	host := strings.TrimSpace(clean[0])
	if host == "" || host == "." || host == ".." || host == "?" {
		return uncPath{}, false
	}
	u := uncPath{Host: host, Full: `\\` + host}
	if len(clean) >= 2 {
		u.Share = clean[1]
		u.Full = `\\` + host + `\` + u.Share
	}
	if len(clean) >= 3 {
		u.Rel = strings.Join(clean[2:], `\`)
		u.Full = u.Full + `\` + u.Rel
	}
	return u, true
}

func (u uncPath) parent() string {
	if u.Share == "" {
		return ""
	}
	if u.Rel == "" {
		return `\\` + u.Host
	}
	i := strings.LastIndex(u.Rel, `\`)
	if i < 0 {
		return `\\` + u.Host + `\` + u.Share
	}
	return `\\` + u.Host + `\` + u.Share + `\` + u.Rel[:i]
}

func parseSMBCredential(cred *protocol.Credential) (*smb2.NTLMInitiator, string, string, error) {
	if cred == nil {
		return &smb2.NTLMInitiator{}, "", "", nil
	}
	user := strings.TrimSpace(cred.Username)
	domain := strings.TrimSpace(cred.Realm)
	if domain == "" {
		if d, u, ok := strings.Cut(user, `\`); ok {
			domain, user = d, u
		} else if u, d, ok := strings.Cut(user, "@"); ok {
			user, domain = u, d
		}
	}
	display := user
	if domain != "" && user != "" {
		display = domain + `\` + user
	}
	init := &smb2.NTLMInitiator{User: user, Domain: domain}
	switch cred.Type {
	case protocol.CredentialTypePlaintext, "":
		init.Password = cred.Password
	case protocol.CredentialTypeHash:
		nt, err := decodeNTHash(cred.Hash)
		if err != nil {
			return nil, "", "", err
		}
		init.Hash = nt
	default:
		return nil, "", "", fmt.Errorf("credential type %q is not supported for SMB shares", cred.Type)
	}
	return init, display, domain, nil
}

func decodeNTHash(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if _, nt, ok := strings.Cut(s, ":"); ok {
		s = strings.TrimSpace(nt)
	}
	if len(s) != 32 {
		return nil, errors.New("NTLM hash must be 32 hex characters (or LM:NT)")
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("invalid NTLM hash hex: %w", err)
	}
	return b, nil
}

func buildSMBInitiator(host string, cred *protocol.Credential) (smb2.Initiator, string, string, func(), error) {
	if cred != nil && cred.Type == protocol.CredentialTypeTicket {
		return buildKrb5Initiator(host, cred)
	}
	init, display, domain, err := parseSMBCredential(cred)
	if err != nil {
		return nil, "", "", nil, err
	}
	return init, display, domain, nil, nil
}

type smbClient struct {
	conn    net.Conn
	session *smb2.Session
	shares  map[string]*smb2.Share
	cleanup func()
}

func openSMB(ctx context.Context, r *runner, t *task, host string, cred *protocol.Credential) (*smbClient, error) {
	init, display, domain, cleanup, err := buildSMBInitiator(host, cred)
	if err != nil {
		return nil, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	addr := net.JoinHostPort(host, "445")
	conn, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", addr)
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		return nil, err
	}
	sess, err := (&smb2.Dialer{Initiator: init}).DialConn(dialCtx, conn, addr)
	if err != nil {
		_ = conn.Close()
		if cleanup != nil {
			cleanup()
		}
		return nil, err
	}
	if cred != nil && display != "" {
		r.taskIdentity(t, display, domain, cred.ID)
	}
	return &smbClient{conn: conn, session: sess, shares: map[string]*smb2.Share{}, cleanup: cleanup}, nil
}

func (c *smbClient) mount(share string) (*smb2.Share, error) {
	key := strings.ToLower(share)
	if fs, ok := c.shares[key]; ok {
		return fs, nil
	}
	fs, err := c.session.Mount(share)
	if err != nil {
		return nil, err
	}
	c.shares[key] = fs
	return fs, nil
}

func (c *smbClient) listShares() ([]smbShareInfo, error) {
	names, err := c.session.ListSharenames()
	if err != nil {
		return nil, err
	}
	out := make([]smbShareInfo, 0, len(names))
	for _, n := range names {
		if n == "" || strings.EqualFold(n, "IPC$") {
			continue
		}
		out = append(out, smbShareInfo{Name: n})
	}
	return out, nil
}

func (c *smbClient) close() {
	if c == nil {
		return
	}
	for _, s := range c.shares {
		_ = s.Umount()
	}
	if c.session != nil {
		_ = c.session.Logoff()
	}
	if c.conn != nil {
		_ = c.conn.Close()
	}
	if c.cleanup != nil {
		c.cleanup()
	}
}

func smbFileEntry(fi os.FileInfo) entry {
	name := fi.Name()
	d := entry{
		LsEntry: protocol.LsEntry{
			Name:   name,
			Type:   entryType(fi.Mode()),
			Hidden: strings.HasPrefix(name, ".") || hiddenFile(fi),
		},
	}
	if !fi.IsDir() {
		sz := uint64(max(fi.Size(), 0))
		d.Size = &sz
	}
	mod := fi.ModTime().Unix()
	d.Modified = &mod
	d.Mode = modeBits(fi)
	return d
}

func shareDirEntries(shares []smbShareInfo) []entry {
	out := make([]entry, 0, len(shares))
	for _, s := range shares {
		e := entry{
			LsEntry: protocol.LsEntry{
				Name:   s.Name,
				Type:   protocol.EntryDir,
				Hidden: strings.HasSuffix(s.Name, "$"),
			},
		}
		if s.Comment != "" {
			e.X = map[string]any{"comment": s.Comment}
		}
		out = append(out, e)
	}
	return out
}

func isSMBDenied(err error) bool {
	if errors.Is(err, fs.ErrPermission) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "access denied") || strings.Contains(msg, "status_access_denied") || strings.Contains(msg, "logon failure")
}

// smbLs lists either a bare \\host's shares or a folder inside \\host\share.
func (r *runner) smbLs(ctx context.Context, t *task, u uncPath, cred *protocol.Credential) {
	if u.Share == "" && useAmbientWindowsServerEnum(cred) {
		shares, err := ambientListShares(u.Host)
		if err != nil {
			if isSMBDenied(err) {
				r.list(t, u.Full, `\`, "", nil, false, protocol.ListingErrDenied)
			}
			r.end(t, false, nil, err.Error())
			return
		}
		r.list(t, u.Full, `\`, "", shareDirEntries(shares), false, 0)
		r.end(t, true, nil, "")
		return
	}

	cli, err := openSMB(ctx, r, t, u.Host, cred)
	if err != nil {
		if isSMBDenied(err) {
			r.list(t, u.Full, `\`, u.parent(), nil, false, protocol.ListingErrDenied)
		}
		r.end(t, false, nil, err.Error())
		return
	}
	defer cli.close()

	if u.Share == "" {
		shares, err := cli.listShares()
		if err != nil {
			if isSMBDenied(err) {
				r.list(t, u.Full, `\`, "", nil, false, protocol.ListingErrDenied)
			}
			r.end(t, false, nil, err.Error())
			return
		}
		r.list(t, u.Full, `\`, "", shareDirEntries(shares), false, 0)
		r.end(t, true, nil, "")
		return
	}

	sh, err := cli.mount(u.Share)
	if err != nil {
		if isSMBDenied(err) {
			r.list(t, u.Full, `\`, u.parent(), nil, false, protocol.ListingErrDenied)
		}
		r.end(t, false, nil, err.Error())
		return
	}
	rel := u.Rel
	if rel == "" {
		rel = "."
	}
	infos, err := sh.ReadDir(rel)
	if err != nil && len(infos) == 0 {
		if isSMBDenied(err) {
			r.list(t, u.Full, `\`, u.parent(), nil, false, protocol.ListingErrDenied)
		}
		r.end(t, false, nil, err.Error())
		return
	}
	entries := make([]entry, 0, len(infos))
	for _, fi := range infos {
		entries = append(entries, smbFileEntry(fi))
	}
	r.list(t, u.Full, `\`, u.parent(), entries, err != nil, 0)
	r.end(t, true, nil, "")
}

// sendSMBFile downloads or streams a single file from an SMB share over an
// in-process SMB2 session.
func (r *runner) sendSMBFile(ctx context.Context, t *task, u uncPath, cred *protocol.Credential, maxRate int64, stream bool) {
	if u.Share == "" || u.Rel == "" {
		r.end(t, false, nil, u.Full+" is not a file")
		return
	}
	cli, err := openSMB(ctx, r, t, u.Host, cred)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	defer cli.close()

	sh, err := cli.mount(u.Share)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	f, err := sh.Open(u.Rel)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	if !info.Mode().IsRegular() {
		r.end(t, false, nil, u.Full+" is not a file")
		return
	}
	x := newTransfer(u.Full, f, uint64(info.Size()), stream)
	x.bucket = newRateBucket(maxRate, time.Now())
	id := x.id
	if failed := r.sendTransfer(ctx, t, x); failed != "" {
		r.end(t, false, nil, failed)
		return
	}
	if stream {
		r.mu.Lock()
		var sum []byte
		if !x.gap && x.hashed == x.total {
			sum = x.sum.Sum(nil)
		}
		r.mu.Unlock()
		r.write(t, []byte(fmt.Sprintf("%s: %d bytes streamed\n", u.Full, x.total)),
			protocol.FileStream{Xfer: id, Path: u.Full, Size: x.total, SHA256: sum})
	} else {
		r.write(t, nil, protocol.FileDownload{Xfer: id, Path: u.Full, Size: x.total, SHA256: x.sum.Sum(nil)})
	}
	r.end(t, true, nil, "")
}

// uploadSMB receives a file (or stream) from core onto an SMB share using a
// temporary .part file in the target folder, verifying SHA-256 before rename.
func (r *runner) uploadSMB(ctx context.Context, t *task, offer *protocol.FileOffer, u uncPath, overwrite bool, maxRate int64, cred *protocol.Credential) {
	if u.Share == "" {
		r.end(t, false, nil, u.Full+": name a share and destination path")
		return
	}
	cli, err := openSMB(ctx, r, t, u.Host, cred)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	defer cli.close()

	sh, err := cli.mount(u.Share)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}

	destRel := u.Rel
	if destRel == "" {
		destRel = offer.Name
	} else if info, err := sh.Stat(destRel); err == nil && info.IsDir() {
		destRel = destRel + `\` + offer.Name
	}
	if info, err := sh.Lstat(destRel); err == nil {
		if !info.Mode().IsRegular() {
			r.end(t, false, nil, `\\`+u.Host+`\`+u.Share+`\`+destRel+" exists and is not a file")
			return
		}
		if !overwrite {
			r.end(t, false, nil, `\\`+u.Host+`\`+u.Share+`\`+destRel+" exists")
			return
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		r.end(t, false, nil, err.Error())
		return
	}

	destFull := `\\` + u.Host + `\` + u.Share + `\` + destRel
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	dirRel := ""
	baseRel := destRel
	if i := strings.LastIndex(destRel, `\`); i >= 0 {
		dirRel, baseRel = destRel[:i], destRel[i+1:]
	}
	tmpRel := "." + baseRel + "." + hex.EncodeToString(rnd[:]) + ".part"
	if dirRel != "" {
		tmpRel = dirRel + `\` + tmpRel
	}

	tmp, err := sh.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	keep := false
	defer func() {
		if !keep {
			_ = tmp.Close()
			_ = sh.Remove(tmpRel)
		}
	}()

	x := &receiving{offer: *offer, file: tmp, sum: sha256.New(), end: make(chan struct{}), sized: !offer.Stream}
	x.bucket = newRateBucket(maxRate, time.Now())
	if x.sized && offer.Size == 0 {
		x.over = true
		close(x.end)
	}
	r.mu.Lock()
	t.recv = x
	r.mu.Unlock()
	log.Printf("task %s: receiving %s (%d bytes) for %s in transfer %s", hex.EncodeToString(t.id)[:8], offer.Name, offer.Size, destFull,
		hex.EncodeToString(offer.Xfer)[:8])
	r.nudge()

	select {
	case <-x.end:
	case <-ctx.Done():
		r.mu.Lock()
		x.finish("stopped")
		r.mu.Unlock()
	}
	r.mu.Lock()
	failed, sum, size, want := x.err, x.sum.Sum(nil), x.offer.Size, x.offer.SHA256
	r.mu.Unlock()
	if failed == "" && !bytes.Equal(sum, want) {
		failed = "the file's SHA-256 is not the one core said"
	}
	if failed == "" {
		if err := tmp.Close(); err != nil {
			failed = err.Error()
		} else {
			if overwrite {
				_ = sh.Remove(destRel)
			}
			if err := sh.Rename(tmpRel, destRel); err != nil {
				failed = err.Error()
			}
		}
	}
	if failed != "" {
		r.end(t, false, nil, failed)
		return
	}
	keep = true
	r.write(t, []byte(fmt.Sprintf("%s: %d bytes\n", destFull, size)),
		protocol.FileUpload{Xfer: offer.Xfer, Path: destFull, Size: size, SHA256: sum})
	r.end(t, true, nil, "")
}

// smbRm removes a file or folder inside an SMB share (never a server or share root).
func (r *runner) smbRm(ctx context.Context, t *task, u uncPath, recursive bool, cred *protocol.Credential) {
	if u.Share == "" || u.Rel == "" {
		r.end(t, false, nil, u.Full+" is a network share's root: not removed")
		return
	}
	cli, err := openSMB(ctx, r, t, u.Host, cred)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	defer cli.close()

	sh, err := cli.mount(u.Share)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	info, err := sh.Lstat(u.Rel)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	kind := "file"
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		kind = "link"
	case info.IsDir():
		kind = "folder"
		if !recursive {
			if entries, err := sh.ReadDir(u.Rel); err == nil && len(entries) > 0 {
				r.end(t, false, nil, fmt.Sprintf("%s is not empty (%d entries): remove it with recursive", u.Full, len(entries)))
				return
			}
		}
	case !info.Mode().IsRegular():
		kind = "other"
	}
	if info.IsDir() && recursive {
		err = sh.RemoveAll(u.Rel)
	} else {
		err = sh.Remove(u.Rel)
	}
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	r.write(t, []byte(fmt.Sprintf("removed %s (%s)\n", u.Full, kind)), nil)
	r.end(t, true, nil, "")
}

// smbWalk walks an SMB server (all disk shares) or share folder breadth first,
// reusing one SMB2 connection for the whole task.
func (r *runner) smbWalk(ctx context.Context, t *task, u uncPath, depth, most int64, hidden bool, cred *protocol.Credential) {
	if u.Share == "" && useAmbientWindowsServerEnum(cred) {
		shares, err := ambientListShares(u.Host)
		if err != nil {
			r.end(t, false, nil, err.Error())
			return
		}
		r.walkAmbientWindowsServer(ctx, t, u.Host, shares, depth, most, hidden)
		return
	}

	cli, err := openSMB(ctx, r, t, u.Host, cred)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	defer cli.close()

	type folder struct {
		u     uncPath
		level int64
	}
	queue := []folder{{u, 0}}
	w := protocol.DirWalk{Root: u.Full}
	reported := time.Now()

	for len(queue) > 0 {
		if !r.waitBacklog(ctx, t) {
			w.Current = ""
			r.write(t, nil, w)
			r.end(t, false, nil, "cancelled")
			return
		}
		if most > 0 && int64(w.Folders+w.Unread) >= most {
			w.Skipped += uint64(len(queue))
			break
		}
		f := queue[0]
		queue = queue[1:]
		w.Current = f.u.Full

		if f.u.Share == "" {
			shares, err := cli.listShares()
			if err != nil {
				w.Unread++
				if isSMBDenied(err) {
					r.list(t, f.u.Full, `\`, "", nil, false, protocol.ListingErrDenied)
				}
				continue
			}
			entries := shareDirEntries(shares)
			for _, s := range entries {
				if (!hidden && s.Hidden) || (depth > 0 && f.level+1 > depth) {
					w.Skipped++
					continue
				}
				queue = append(queue, folder{
					u:     uncPath{Host: f.u.Host, Share: s.Name, Full: `\\` + f.u.Host + `\` + s.Name},
					level: f.level + 1,
				})
			}
			r.list(t, f.u.Full, `\`, "", entries, false, 0)
			w.Folders++
			w.Entries += uint64(len(entries))
			if time.Since(reported) >= walkReport {
				r.write(t, nil, w)
				reported = time.Now()
			}
			continue
		}

		sh, err := cli.mount(f.u.Share)
		if err != nil {
			w.Unread++
			if isSMBDenied(err) {
				r.list(t, f.u.Full, `\`, f.u.parent(), nil, false, protocol.ListingErrDenied)
			}
			continue
		}
		rel := f.u.Rel
		if rel == "" {
			rel = "."
		}
		infos, err := sh.ReadDir(rel)
		if err != nil && len(infos) == 0 {
			w.Unread++
			if isSMBDenied(err) {
				r.list(t, f.u.Full, `\`, f.u.parent(), nil, false, protocol.ListingErrDenied)
			}
			continue
		}
		entries := make([]entry, 0, len(infos))
		for _, fi := range infos {
			de := smbFileEntry(fi)
			entries = append(entries, de)
			if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if (!hidden && de.Hidden) || (depth > 0 && f.level+1 > depth) {
				w.Skipped++
				continue
			}
			childRel := fi.Name()
			if f.u.Rel != "" {
				childRel = f.u.Rel + `\` + fi.Name()
			}
			queue = append(queue, folder{
				u:     uncPath{Host: f.u.Host, Share: f.u.Share, Rel: childRel, Full: f.u.Full + `\` + fi.Name()},
				level: f.level + 1,
			})
		}
		r.list(t, f.u.Full, `\`, f.u.parent(), entries, err != nil, 0)
		w.Folders++
		w.Entries += uint64(len(entries))
		if time.Since(reported) >= walkReport {
			r.write(t, nil, w)
			reported = time.Now()
		}
	}
	w.Current = ""
	r.write(t, nil, w)
	r.end(t, true, nil, "")
}

func (r *runner) walkAmbientWindowsServer(ctx context.Context, t *task, host string, shares []smbShareInfo, depth, most int64, hidden bool) {
	root := `\\` + host
	w := protocol.DirWalk{Root: root, Folders: 1}
	shareEntries := shareDirEntries(shares)
	r.list(t, root, `\`, "", shareEntries, false, 0)
	w.Entries += uint64(len(shareEntries))

	type folder struct {
		path  string
		level int64
	}
	var queue []folder
	for _, s := range shareEntries {
		if (!hidden && s.Hidden) || (depth > 0 && 1 > depth) {
			w.Skipped++
			continue
		}
		queue = append(queue, folder{path: root + `\` + s.Name, level: 1})
	}
	reported := time.Now()
	for len(queue) > 0 {
		if !r.waitBacklog(ctx, t) {
			w.Current = ""
			r.write(t, nil, w)
			r.end(t, false, nil, "cancelled")
			return
		}
		if most > 0 && int64(w.Folders+w.Unread) >= most {
			w.Skipped += uint64(len(queue))
			break
		}
		f := queue[0]
		queue = queue[1:]
		w.Current = f.path
		u, _ := parseUNCPath(f.path)
		dir, err := os.ReadDir(f.path)
		if err != nil && len(dir) == 0 {
			w.Unread++
			if errors.Is(err, fs.ErrPermission) {
				r.list(t, f.path, `\`, u.parent(), nil, false, protocol.ListingErrDenied)
			}
			continue
		}
		entries := make([]entry, 0, len(dir))
		for _, e := range dir {
			de := dirEntry(f.path, e)
			entries = append(entries, de)
			if !e.IsDir() {
				continue
			}
			if (!hidden && de.Hidden) || (depth > 0 && f.level+1 > depth) {
				w.Skipped++
				continue
			}
			queue = append(queue, folder{path: filepath.Join(f.path, e.Name()), level: f.level + 1})
		}
		r.list(t, f.path, `\`, u.parent(), entries, err != nil, 0)
		w.Folders++
		w.Entries += uint64(len(entries))
		if time.Since(reported) >= walkReport {
			r.write(t, nil, w)
			reported = time.Now()
		}
	}
	w.Current = ""
	r.write(t, nil, w)
	r.end(t, true, nil, "")
}

// smbMassDownload walks an SMB server or share breadth first and downloads
// matching regular files over a single shared SMB2 session.
func (r *runner) smbMassDownload(ctx context.Context, t *task, u uncPath, exts map[string]bool, cutoff time.Time, checkAge bool, maxSize int64, bucket *rateBucket, cred *protocol.Credential, skip map[[8]byte]struct{}) {
	if u.Share == "" && useAmbientWindowsServerEnum(cred) {
		shares, err := ambientListShares(u.Host)
		if err != nil {
			r.end(t, false, nil, err.Error())
			return
		}
		var roots []string
		for _, s := range shares {
			roots = append(roots, `\\`+u.Host+`\`+s.Name)
		}
		r.massDownloadLocalQueue(ctx, t, u.Full, roots, exts, cutoff, checkAge, maxSize, bucket, 1, uint64(len(shares)), skip)
		return
	}

	cli, err := openSMB(ctx, r, t, u.Host, cred)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	defer cli.close()

	queue := []uncPath{u}
	m := protocol.MassFileDownload{Root: u.Full}
	reported := time.Now()
	report := func() {
		if time.Since(reported) >= walkReport {
			r.write(t, nil, m)
			reported = time.Now()
		}
	}

	for len(queue) > 0 {
		if ctx.Err() != nil {
			m.Current = ""
			r.write(t, nil, m)
			r.end(t, false, nil, "cancelled")
			return
		}
		cur := queue[0]
		queue = queue[1:]
		m.Current = cur.Full

		if cur.Share == "" {
			shares, err := cli.listShares()
			if err != nil {
				m.Unread++
				report()
				continue
			}
			m.Folders++
			m.Entries += uint64(len(shares))
			for _, s := range shares {
				queue = append(queue, uncPath{Host: cur.Host, Share: s.Name, Full: `\\` + cur.Host + `\` + s.Name})
			}
			report()
			continue
		}

		sh, err := cli.mount(cur.Share)
		if err != nil {
			m.Unread++
			report()
			continue
		}
		rel := cur.Rel
		if rel == "" {
			rel = "."
		}
		infos, err := sh.ReadDir(rel)
		if err != nil && len(infos) == 0 {
			m.Unread++
			report()
			continue
		}
		m.Folders++
		m.Entries += uint64(len(infos))

		for _, fi := range infos {
			if ctx.Err() != nil {
				m.Current = ""
				r.write(t, nil, m)
				r.end(t, false, nil, "cancelled")
				return
			}
			childRel := fi.Name()
			if cur.Rel != "" {
				childRel = cur.Rel + `\` + fi.Name()
			}
			full := cur.Full + `\` + fi.Name()
			if fi.Mode()&os.ModeSymlink != 0 {
				m.Skipped++
				continue
			}
			if fi.IsDir() {
				queue = append(queue, uncPath{Host: cur.Host, Share: cur.Share, Rel: childRel, Full: full})
				continue
			}
			if !fi.Mode().IsRegular() {
				m.Skipped++
				continue
			}
			if len(skip) > 0 && hasProgressHash(skip, full) {
				m.Skipped++
				continue
			}
			if len(exts) > 0 && !exts[strings.ToLower(filepath.Ext(fi.Name()))] {
				m.Skipped++
				continue
			}
			if checkAge && fi.ModTime().Before(cutoff) {
				m.Skipped++
				continue
			}
			if maxSize > 0 && fi.Size() > maxSize {
				m.Skipped++
				continue
			}

			m.Matched++
			m.Current = full
			report()

			size, failed := r.sendSMBMatchedFile(ctx, t, sh, childRel, full, bucket)
			if ctx.Err() != nil {
				m.Current = ""
				r.write(t, nil, m)
				r.end(t, false, nil, "cancelled")
				return
			}
			if failed != "" {
				m.Failed++
			} else {
				m.Downloaded++
				m.Bytes += size
			}
			report()
		}
		report()
	}

	m.Current = ""
	r.write(t, nil, m)
	r.end(t, true, nil, "")
}

func (r *runner) sendSMBMatchedFile(ctx context.Context, t *task, sh *smb2.Share, rel, full string, bucket *rateBucket) (uint64, string) {
	f, err := sh.Open(rel)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0, err.Error()
	}
	if !info.Mode().IsRegular() {
		return 0, full + " is not a file"
	}
	x := newTransfer(full, f, uint64(info.Size()), false)
	x.bucket = bucket
	if failed := r.sendTransfer(ctx, t, x); failed != "" {
		return 0, failed
	}
	return x.total, ""
}
