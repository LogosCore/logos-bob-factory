package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// regChunk is how many subkeys/values one registry listing piece carries at most.
const regChunk = 250

type regReadResult struct {
	modified *int64
	sid      string
	user     string
	subkeys  []protocol.RegSubkeyWire
	values   []protocol.RegValueWire
	errCode  int
	errMsg   string
}

func (r *runner) regUsers(t *task) {
	users, err := hostRegUsers()
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	r.mu.Lock()
	budget := r.perMessageLocked() / 2
	r.mu.Unlock()
	for _, part := range regUsersParts(users, budget) {
		r.write(t, nil, part)
	}
	r.end(t, true, nil, "")
}

func regUsersParts(users []protocol.RegUser, budget int) []protocol.RegUsers {
	parts := []protocol.RegUsers{{}}
	used := 16
	for _, u := range users {
		size := 64
		if b, err := protocol.WireResultData(protocol.RegUsers{Users: []protocol.RegUser{u}}); err == nil {
			size = len(b)
		}
		last := &parts[len(parts)-1]
		if len(last.Users) > 0 && used+size > budget {
			parts = append(parts, protocol.RegUsers{})
			last, used = &parts[len(parts)-1], 16
		}
		last.Users = append(last.Users, u)
		used += size
	}
	return parts
}

func (r *runner) regLs(t *task, args protocol.Args) {
	rawPath, _ := protocol.ArgString(args, regLsPath)
	targetUser, _ := protocol.ArgString(args, regLsUser)
	norm, _, err := protocol.NormalizeRegPath(rawPath)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	res, err := hostRegReadKey(norm, targetUser)
	if err != nil {
		if res.errCode != 0 {
			r.regList(t, norm, nil, res.sid, res.user, nil, nil, false, res.errCode, res.errMsg)
		}
		r.end(t, false, nil, err.Error())
		return
	}
	r.regList(t, norm, res.modified, res.sid, res.user, res.subkeys, res.values, false, 0, "")
	r.end(t, true, nil, "")
}

func (r *runner) regWalk(ctx context.Context, t *task, args protocol.Args) {
	rawPath, _ := protocol.ArgString(args, regWalkPath)
	targetUser, _ := protocol.ArgString(args, regWalkUser)
	depth, _ := protocol.ArgInt(args, regWalkDepth)
	maxKeys, _ := protocol.ArgInt(args, regWalkMaxKeys)

	root, _, err := protocol.NormalizeRegPath(rawPath)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}

	type item struct {
		path  string
		level int64
	}
	queue := []item{{path: root, level: 0}}
	w := protocol.RegWalk{Root: root}
	reported := time.Now()
	first := true

	for len(queue) > 0 {
		if !r.waitBacklog(ctx, t) {
			w.Current = ""
			r.write(t, nil, w)
			r.end(t, false, nil, "cancelled")
			return
		}
		if maxKeys > 0 && int64(w.Keys+w.Unread) >= maxKeys {
			w.Skipped += uint64(len(queue))
			break
		}
		cur := queue[0]
		queue = queue[1:]
		w.Current = cur.path

		res, err := hostRegReadKey(cur.path, targetUser)
		if first {
			first = false
			if res.sid != "" {
				w.SID = res.sid
			}
			if res.user != "" {
				w.User = res.user
			}
			if err != nil && res.errCode == 0 {
				r.end(t, false, nil, err.Error())
				return
			}
		}
		if err != nil {
			w.Unread++
			if res.errCode != 0 {
				r.regList(t, cur.path, nil, res.sid, res.user, nil, nil, false, res.errCode, res.errMsg)
			}
			continue
		}
		r.regList(t, cur.path, res.modified, res.sid, res.user, res.subkeys, res.values, false, 0, "")
		w.Keys++
		w.Values += uint64(len(res.values))

		for _, sk := range res.subkeys {
			if depth > 0 && cur.level+1 > depth {
				w.Skipped++
				continue
			}
			queue = append(queue, item{path: cur.path + `\` + sk.Name, level: cur.level + 1})
		}
		if time.Since(reported) >= walkReport {
			r.write(t, nil, w)
			reported = time.Now()
		}
	}
	w.Current = ""
	r.write(t, nil, w)
	r.end(t, true, nil, "")
}

func (r *runner) regSearch(ctx context.Context, t *task, args protocol.Args) {
	rawPath, _ := protocol.ArgString(args, regSearchPath)
	query, _ := protocol.ArgString(args, regSearchQuery)
	targetUser, _ := protocol.ArgString(args, regSearchUser)
	depth, _ := protocol.ArgInt(args, regSearchDepth)
	maxMatches, _ := protocol.ArgInt(args, regSearchMaxMatches)

	root, _, err := protocol.NormalizeRegPath(rawPath)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	if strings.TrimSpace(query) == "" {
		r.end(t, false, nil, "search query is empty")
		return
	}
	match := regMatchQuery(query)

	type item struct {
		path  string
		level int64
	}
	queue := []item{{path: root, level: 0}}
	w := protocol.RegWalk{Root: root}
	reported := time.Now()
	first := true

	for len(queue) > 0 {
		if !r.waitBacklog(ctx, t) {
			w.Current = ""
			r.write(t, nil, w)
			r.end(t, false, nil, "cancelled")
			return
		}
		if maxMatches > 0 && int64(w.Matches) >= maxMatches {
			w.Skipped += uint64(len(queue))
			break
		}
		cur := queue[0]
		queue = queue[1:]
		w.Current = cur.path

		res, err := hostRegReadKey(cur.path, targetUser)
		if first {
			first = false
			if res.sid != "" {
				w.SID = res.sid
			}
			if res.user != "" {
				w.User = res.user
			}
			if err != nil && res.errCode == 0 {
				r.end(t, false, nil, err.Error())
				return
			}
		}
		if err != nil {
			w.Unread++
			continue
		}
		w.Keys++
		w.Values += uint64(len(res.values))

		var matchedSubkeys []protocol.RegSubkeyWire
		for _, sk := range res.subkeys {
			if match(sk.Name) {
				matchedSubkeys = append(matchedSubkeys, sk)
			}
			if depth > 0 && cur.level+1 > depth {
				w.Skipped++
				continue
			}
			queue = append(queue, item{path: cur.path + `\` + sk.Name, level: cur.level + 1})
		}
		var matchedValues []protocol.RegValueWire
		for _, v := range res.values {
			if match(v.Name) || match(regValueTextForSearch(v)) {
				matchedValues = append(matchedValues, v)
			}
		}
		keyName := cur.path
		if idx := strings.LastIndex(cur.path, `\`); idx >= 0 {
			keyName = cur.path[idx+1:]
		}
		keyHit := match(keyName)
		if keyHit || len(matchedSubkeys) > 0 || len(matchedValues) > 0 {
			hits := uint64(len(matchedSubkeys) + len(matchedValues))
			if keyHit && hits == 0 {
				hits = 1
			}
			w.Matches += hits
			r.regList(t, cur.path, res.modified, res.sid, res.user, matchedSubkeys, matchedValues, true, 0, "")
		}
		if time.Since(reported) >= walkReport {
			r.write(t, nil, w)
			reported = time.Now()
		}
	}
	w.Current = ""
	r.write(t, nil, w)
	r.end(t, true, nil, "")
}

func (r *runner) regCreateKey(t *task, args protocol.Args) {
	rawPath, _ := protocol.ArgString(args, regCreateKeyPath)
	targetUser, _ := protocol.ArgString(args, regCreateKeyUser)
	norm, _, err := protocol.NormalizeRegPath(rawPath)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	if err := hostRegCreateKey(norm, targetUser); err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	r.write(t, []byte("created "+norm+"\n"), nil)
	r.end(t, true, nil, "")
}

func (r *runner) regDeleteKey(t *task, args protocol.Args) {
	rawPath, _ := protocol.ArgString(args, regDeleteKeyPath)
	recursive := argBool(args, regDeleteKeyRecursive, false)
	targetUser, _ := protocol.ArgString(args, regDeleteKeyUser)
	norm, parent, err := protocol.NormalizeRegPath(rawPath)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	if parent == "" {
		r.end(t, false, nil, "cannot delete a registry hive root")
		return
	}
	if err := hostRegDeleteKey(norm, recursive, targetUser); err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	r.write(t, []byte("deleted "+norm+"\n"), nil)
	r.end(t, true, nil, "")
}

func (r *runner) regSetValue(t *task, args protocol.Args) {
	rawPath, _ := protocol.ArgString(args, regSetValuePath)
	name, _ := protocol.ArgString(args, regSetValueName)
	targetUser, _ := protocol.ArgString(args, regSetValueUser)
	valArg, err := protocol.ArgRegValue(args, regSetValueValue)
	if err != nil || valArg == nil {
		if err == nil {
			err = errors.New("missing value")
		}
		r.end(t, false, nil, err.Error())
		return
	}
	norm, _, err := protocol.NormalizeRegPath(rawPath)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	if err := hostRegSetValue(norm, name, valArg, targetUser); err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	label := name
	if label == "" {
		label = "(Default)"
	}
	r.write(t, []byte(fmt.Sprintf("set %s\\%s (%s)\n", norm, label, protocol.RegTypeName(valArg.Type))), nil)
	r.end(t, true, nil, "")
}

func (r *runner) regDeleteValue(t *task, args protocol.Args) {
	rawPath, _ := protocol.ArgString(args, regDeleteValuePath)
	name, _ := protocol.ArgString(args, regDeleteValueName)
	targetUser, _ := protocol.ArgString(args, regDeleteValueUser)
	norm, _, err := protocol.NormalizeRegPath(rawPath)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	if err := hostRegDeleteValue(norm, name, targetUser); err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	label := name
	if label == "" {
		label = "(Default)"
	}
	r.write(t, []byte(fmt.Sprintf("deleted %s\\%s\n", norm, label)), nil)
	r.end(t, true, nil, "")
}

// regList adds a Windows registry key listing to a task's result, split into
// pieces that fit half a message each.
func (r *runner) regList(t *task, path string, modified *int64, sid, user string,
	subkeys []protocol.RegSubkeyWire, values []protocol.RegValueWire, partial bool, errCode int, errMsg string) {
	r.mu.Lock()
	id := t.regListings
	t.regListings++
	budget := r.perMessageLocked() / 2
	if budget < 4096 {
		budget = 4096
	}
	if errCode != 0 {
		p := protocol.RegPieceWire{
			ID:     id,
			Part:   0,
			Last:   true,
			Path:   path,
			Err:    errCode,
			ErrMsg: errMsg,
			SID:    sid,
			User:   user,
		}
		size := 64
		if b, err := protocol.MarshalCBOR(p); err == nil {
			size = len(b)
		}
		t.regPieces, t.regSizes = append(t.regPieces, p), append(t.regSizes, size)
		r.mu.Unlock()
		r.nudge()
		return
	}

	si, vi := 0, 0
	for partNum := uint64(0); ; partNum++ {
		p := protocol.RegPieceWire{ID: id, Part: partNum}
		used := 32
		if partNum == 0 {
			p.Path = path
			p.Modified = modified
			p.SID = sid
			p.User = user
			used += len(path) + len(sid) + len(user) + 24
		}
		count := 0
		for si < len(subkeys) && count < regChunk {
			sz := len(subkeys[si].Name) + 16
			if count > 0 && used+sz > budget {
				break
			}
			p.Subkeys = append(p.Subkeys, subkeys[si])
			used += sz
			si++
			count++
		}
		for vi < len(values) && count < regChunk {
			sz := estimateRegValueSize(values[vi])
			if count > 0 && used+sz > budget {
				break
			}
			p.Values = append(p.Values, values[vi])
			used += sz
			vi++
			count++
		}
		p.Last = si >= len(subkeys) && vi >= len(values)
		p.Partial = p.Last && partial
		size := 64
		if b, err := protocol.MarshalCBOR(p); err == nil {
			size = len(b)
		}
		t.regPieces, t.regSizes = append(t.regPieces, p), append(t.regSizes, size)
		if p.Last {
			break
		}
	}
	r.mu.Unlock()
	r.nudge()
}

func estimateRegValueSize(v protocol.RegValueWire) int {
	sz := len(v.Name) + 32
	switch d := v.Data.(type) {
	case string:
		sz += len(d)
	case []byte:
		sz += len(d)
	case []string:
		for _, s := range d {
			sz += len(s) + 4
		}
	}
	return sz
}

// regMatchQuery returns a case-insensitive matcher: glob when query contains
// '*' or '?', substring otherwise.
func regMatchQuery(query string) func(string) bool {
	q := strings.ToLower(query)
	if strings.ContainsAny(q, "*?") {
		return func(s string) bool {
			return globMatch(q, strings.ToLower(s))
		}
	}
	return func(s string) bool {
		return strings.Contains(strings.ToLower(s), q)
	}
}

func globMatch(pattern, s string) bool {
	p, t := []rune(pattern), []rune(s)
	pi, ti := 0, 0
	starIdx, matchIdx := -1, 0
	for ti < len(t) {
		if pi < len(p) && (p[pi] == '?' || p[pi] == t[ti]) {
			pi++
			ti++
		} else if pi < len(p) && p[pi] == '*' {
			starIdx = pi
			matchIdx = ti
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			ti = matchIdx
		} else {
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

func regValueTextForSearch(v protocol.RegValueWire) string {
	switch v.Type {
	case protocol.RegTypeSZ, protocol.RegTypeExpandSZ, protocol.RegTypeLink:
		s, _ := v.Data.(string)
		return s
	case protocol.RegTypeMultiSZ:
		if list, ok := v.Data.([]string); ok {
			return strings.Join(list, "\n")
		}
	}
	return ""
}

// decodeRegValueWire decodes raw Win32 registry value bytes into a
// protocol.RegValueWire, enforcing the 16 KiB inline cap.
func decodeRegValueWire(name string, typ uint32, raw []byte) protocol.RegValueWire {
	sz := uint64(len(raw))
	out := protocol.RegValueWire{
		Name: name,
		Type: uint64(typ),
		Size: &sz,
	}
	switch uint64(typ) {
	case protocol.RegTypeSZ, protocol.RegTypeExpandSZ, protocol.RegTypeLink:
		if len(raw)%2 == 0 {
			s := decodeUTF16LE(raw)
			s = strings.TrimRight(s, "\x00")
			if len(s) > protocol.MaxRegValueInline {
				out.Data = truncateUTF8(s, protocol.MaxRegValueInline)
				out.Truncated = true
			} else if s != "" {
				out.Data = s
			}
			return out
		}
	case protocol.RegTypeMultiSZ:
		if len(raw)%2 == 0 {
			items := decodeUTF16LEMulti(raw)
			total := 0
			var kept []string
			for _, it := range items {
				if total+len(it)+1 > protocol.MaxRegValueInline {
					out.Truncated = true
					break
				}
				kept = append(kept, it)
				total += len(it) + 1
			}
			if len(kept) > 0 {
				out.Data = kept
			}
			return out
		}
	case protocol.RegTypeDWORD:
		if len(raw) == 4 {
			out.Data = uint64(binary.LittleEndian.Uint32(raw))
			return out
		}
	case protocol.RegTypeDWORDBE:
		if len(raw) == 4 {
			out.Data = uint64(binary.BigEndian.Uint32(raw))
			return out
		}
	case protocol.RegTypeQWORD:
		if len(raw) == 8 {
			out.Data = binary.LittleEndian.Uint64(raw)
			return out
		}
	}
	// Binary, none, resource types, unknown dwType, or malformed bytes.
	if len(raw) > protocol.MaxRegValueInline {
		cp := make([]byte, protocol.MaxRegValueInline)
		copy(cp, raw[:protocol.MaxRegValueInline])
		out.Data = cp
		out.Truncated = true
	} else if len(raw) > 0 {
		cp := make([]byte, len(raw))
		copy(cp, raw)
		out.Data = cp
	}
	return out
}

// encodeRegValueBytes encodes a protocol.RegValueArg into Win32 dwType and raw bytes.
func encodeRegValueBytes(arg *protocol.RegValueArg) (uint32, []byte, error) {
	if arg == nil {
		return 0, nil, errors.New("value is required")
	}
	switch arg.Type {
	case protocol.RegTypeSZ, protocol.RegTypeExpandSZ, protocol.RegTypeLink:
		s, _ := arg.Data.(string)
		return uint32(arg.Type), encodeUTF16LE(s + "\x00"), nil
	case protocol.RegTypeMultiSZ:
		var list []string
		switch d := arg.Data.(type) {
		case []string:
			list = d
		case []any:
			for _, it := range d {
				s, ok := it.(string)
				if !ok {
					return 0, nil, fmt.Errorf("multi_sz item has type %T", it)
				}
				list = append(list, s)
			}
		}
		var b strings.Builder
		for _, s := range list {
			b.WriteString(s)
			b.WriteByte(0)
		}
		b.WriteByte(0)
		return uint32(arg.Type), encodeUTF16LE(b.String()), nil
	case protocol.RegTypeDWORD:
		n, err := toUint64(arg.Data)
		if err != nil {
			return 0, nil, err
		}
		buf := make([]byte, 4)
		binary.LittleEndian.PutUint32(buf, uint32(n))
		return uint32(arg.Type), buf, nil
	case protocol.RegTypeDWORDBE:
		n, err := toUint64(arg.Data)
		if err != nil {
			return 0, nil, err
		}
		buf := make([]byte, 4)
		binary.BigEndian.PutUint32(buf, uint32(n))
		return uint32(arg.Type), buf, nil
	case protocol.RegTypeQWORD:
		n, err := toUint64(arg.Data)
		if err != nil {
			return 0, nil, err
		}
		buf := make([]byte, 8)
		binary.LittleEndian.PutUint64(buf, n)
		return uint32(arg.Type), buf, nil
	case protocol.RegTypeBinary, protocol.RegTypeNone:
		if arg.Data == nil {
			return uint32(arg.Type), nil, nil
		}
		b, ok := arg.Data.([]byte)
		if !ok {
			return 0, nil, fmt.Errorf("binary value has type %T", arg.Data)
		}
		return uint32(arg.Type), b, nil
	default:
		return 0, nil, fmt.Errorf("unsupported registry value type %d", arg.Type)
	}
}

func toUint64(v any) (uint64, error) {
	switch n := v.(type) {
	case uint64:
		return n, nil
	case int64:
		if n < 0 {
			return 0, errors.New("integer value cannot be negative")
		}
		return uint64(n), nil
	default:
		return 0, fmt.Errorf("expected integer, got %T", v)
	}
}

func decodeUTF16LE(raw []byte) string {
	u16 := make([]uint16, len(raw)/2)
	for i := range u16 {
		u16[i] = binary.LittleEndian.Uint16(raw[i*2:])
	}
	return string(utf16.Decode(u16))
}

func decodeUTF16LEMulti(raw []byte) []string {
	s := decodeUTF16LE(raw)
	s = strings.TrimRight(s, "\x00")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\x00")
}

func encodeUTF16LE(s string) []byte {
	u16 := utf16.Encode([]rune(s))
	buf := make([]byte, len(u16)*2)
	for i, c := range u16 {
		binary.LittleEndian.PutUint16(buf[i*2:], c)
	}
	return buf
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	b := []byte(s[:maxBytes])
	for len(b) > 0 && (b[len(b)-1]&0xc0) == 0x80 {
		b = b[:len(b)-1]
	}
	if len(b) > 0 && (b[len(b)-1]&0x80) != 0 {
		// Drop a potentially incomplete multi-byte lead byte at the cut.
		b = b[:len(b)-1]
	}
	return string(b)
}
