package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

func TestRegValueEncodeDecodeRoundtrip(t *testing.T) {
	cases := []struct {
		name string
		arg  protocol.RegValueArg
	}{
		{"sz", protocol.RegValueArg{Type: protocol.RegTypeSZ, Data: "Hello World"}},
		{"", protocol.RegValueArg{Type: protocol.RegTypeSZ, Data: ""}},
		{"expand_sz", protocol.RegValueArg{Type: protocol.RegTypeExpandSZ, Data: `%SystemRoot%\System32`}},
		{"multi_sz", protocol.RegValueArg{Type: protocol.RegTypeMultiSZ, Data: []string{"one", "two", "three"}}},
		{"dword", protocol.RegValueArg{Type: protocol.RegTypeDWORD, Data: uint64(0x1f90)}},
		{"dword_be", protocol.RegValueArg{Type: protocol.RegTypeDWORDBE, Data: uint64(0x12345678)}},
		{"qword", protocol.RegValueArg{Type: protocol.RegTypeQWORD, Data: uint64(0xdeadbeefcafebabe)}},
		{"binary", protocol.RegValueArg{Type: protocol.RegTypeBinary, Data: []byte{0xde, 0xad, 0xbe, 0xef}}},
		{"none", protocol.RegValueArg{Type: protocol.RegTypeNone, Data: []byte{1, 2, 3}}},
	}
	for _, tc := range cases {
		typ, raw, err := encodeRegValueBytes(&tc.arg)
		if err != nil {
			t.Fatalf("%s encode: %v", tc.name, err)
		}
		got := decodeRegValueWire(tc.name, typ, raw)
		if got.Type != tc.arg.Type || got.Truncated {
			t.Fatalf("%s decode: %+v", tc.name, got)
		}
		switch want := tc.arg.Data.(type) {
		case string:
			if got.Data != want {
				t.Errorf("%s: got %#v, want %#v", tc.name, got.Data, want)
			}
		case uint64:
			if got.Data != want {
				t.Errorf("%s: got %#v, want %#v", tc.name, got.Data, want)
			}
		case []byte:
			if b, ok := got.Data.([]byte); !ok || !bytes.Equal(b, want) {
				t.Errorf("%s: got %#v, want %#v", tc.name, got.Data, want)
			}
		case []string:
			if sl, ok := got.Data.([]string); !ok || strings.Join(sl, "|") != strings.Join(want, "|") {
				t.Errorf("%s: got %#v, want %#v", tc.name, got.Data, want)
			}
		}
	}

	// Malformed DWORD (2 bytes) falls back to raw bytes.
	mal := decodeRegValueWire("bad_dword", uint32(protocol.RegTypeDWORD), []byte{0x01, 0x02})
	if b, ok := mal.Data.([]byte); !ok || !bytes.Equal(b, []byte{0x01, 0x02}) {
		t.Fatalf("malformed dword: %+v", mal)
	}

	// Oversized string value is truncated at MaxRegValueInline.
	big := strings.Repeat("A", protocol.MaxRegValueInline+100)
	_, rawBig, err := encodeRegValueBytes(&protocol.RegValueArg{Type: protocol.RegTypeSZ, Data: big})
	if err != nil {
		t.Fatal(err)
	}
	trunc := decodeRegValueWire("big", uint32(protocol.RegTypeSZ), rawBig)
	if !trunc.Truncated || trunc.Size == nil || *trunc.Size != uint64(len(rawBig)) {
		t.Fatalf("expected truncated: %+v", trunc)
	}
	if s, ok := trunc.Data.(string); !ok || len(s) > protocol.MaxRegValueInline {
		t.Fatalf("truncated string exceeded inline cap: len=%d", len(s))
	}
}

func TestRegMatchQuery(t *testing.T) {
	sub := regMatchQuery("Run")
	if !sub("CurrentVersion\\RunOnce") || sub("Microsoft") {
		t.Fatal("substring match failed")
	}
	glob := regMatchQuery("*pass?ord*")
	if !glob("MyPasswordHash") || glob("passord") {
		t.Fatal("glob match failed")
	}
}

func TestRegUsersPartsAndRegListPieces(t *testing.T) {
	users := []protocol.RegUser{
		{SID: "S-1-5-18", User: `NT AUTHORITY\SYSTEM`, ProfilePath: `C:\Windows\system32\config\systemprofile`, Loaded: true},
		{SID: "S-1-5-21-1001", User: `CORP\alice`, ProfilePath: `C:\Users\alice`, Loaded: false},
	}
	parts := regUsersParts(users, 128)
	if len(parts) < 2 {
		t.Fatalf("expected multiple parts for small budget, got %d", len(parts))
	}
	total := 0
	for _, p := range parts {
		total += len(p.Users)
	}
	if total != len(users) {
		t.Fatalf("got %d users across parts, want %d", total, len(users))
	}

	r := newRunner(description{}, nil)
	tk := &task{id: bytes.Repeat([]byte{1}, 16)}
	var subkeys []protocol.RegSubkeyWire
	for i := 0; i < regChunk+10; i++ {
		subkeys = append(subkeys, protocol.RegSubkeyWire{Name: "Subkey_" + strings.Repeat("x", 8)})
	}
	mod := int64(1700000000)
	r.regList(tk, `HKCU\Software`, &mod, "S-1-5-21-1001", `CORP\alice`, subkeys, nil, false, 0, "")
	if len(tk.regPieces) < 2 {
		t.Fatalf("expected multi-piece reg listing, got %d", len(tk.regPieces))
	}
	for i, p := range tk.regPieces {
		if err := p.Validate(); err != nil {
			t.Fatalf("piece %d invalid: %v", i, err)
		}
		if i == 0 && (p.SID != "S-1-5-21-1001" || p.User != `CORP\alice` || p.Path != `HKCU\Software`) {
			t.Fatalf("piece 0 metadata: %+v", p)
		}
		if i > 0 && (p.SID != "" || p.User != "" || p.Path != "") {
			t.Fatalf("piece %d should not carry part-0 metadata: %+v", i, p)
		}
	}
	if !tk.regPieces[len(tk.regPieces)-1].Last {
		t.Fatal("last piece must have Last=true")
	}
}
