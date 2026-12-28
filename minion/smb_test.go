package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"reflect"
	"testing"
	"time"

	"github.com/cloudsoda/go-smb2"
	"github.com/jcmturner/gofork/encoding/asn1"
	"github.com/jcmturner/gokrb5/v8/asn1tools"
	"github.com/jcmturner/gokrb5/v8/messages"
	"github.com/jcmturner/gokrb5/v8/types"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

func TestSMBParseUNCPath(t *testing.T) {
	cases := []struct {
		raw    string
		ok     bool
		host   string
		share  string
		rel    string
		full   string
		parent string
	}{
		{raw: `\\filesrv01`, ok: true, host: "filesrv01", full: `\\filesrv01`, parent: ""},
		{raw: `\\filesrv01\`, ok: true, host: "filesrv01", full: `\\filesrv01`, parent: ""},
		{raw: `\\filesrv01\Finance`, ok: true, host: "filesrv01", share: "Finance", full: `\\filesrv01\Finance`, parent: `\\filesrv01`},
		{raw: `\\filesrv01\Finance\Q4\report.xlsx`, ok: true, host: "filesrv01", share: "Finance", rel: `Q4\report.xlsx`, full: `\\filesrv01\Finance\Q4\report.xlsx`, parent: `\\filesrv01\Finance\Q4`},
		{raw: `\\10.10.1.5/Share/Sub/`, ok: true, host: "10.10.1.5", share: "Share", rel: `Sub`, full: `\\10.10.1.5\Share\Sub`, parent: `\\10.10.1.5\Share`},
		{raw: `C:\Users\bob`, ok: false},
		{raw: `/etc/hosts`, ok: false},
		{raw: `\\`, ok: false},
		{raw: `\\?\C:\Windows`, ok: false},
		{raw: `\\.\pipe\foo`, ok: false},
	}

	for _, tc := range cases {
		u, ok := parseUNCPath(tc.raw)
		if ok != tc.ok {
			t.Fatalf("parseUNCPath(%q) ok=%v, want %v", tc.raw, ok, tc.ok)
		}
		if !ok {
			continue
		}
		if u.Host != tc.host || u.Share != tc.share || u.Rel != tc.rel || u.Full != tc.full {
			t.Fatalf("parseUNCPath(%q) = %+v", tc.raw, u)
		}
		if got := u.parent(); got != tc.parent {
			t.Fatalf("(%q).parent() = %q, want %q", tc.raw, got, tc.parent)
		}
	}
}

func TestSMBParseCredential(t *testing.T) {
	init, display, domain, err := parseSMBCredential(nil)
	if err != nil || init.User != "" || display != "" || domain != "" {
		t.Fatalf("nil credential: init=%+v display=%q domain=%q err=%v", init, display, domain, err)
	}

	init, display, domain, err = parseSMBCredential(&protocol.Credential{
		ID:       "cred-1",
		Type:     protocol.CredentialTypePlaintext,
		Username: "svc_backup",
		Realm:    "CORP",
		Password: "secret",
	})
	if err != nil {
		t.Fatalf("plaintext realm: %v", err)
	}
	if init.User != "svc_backup" || init.Domain != "CORP" || init.Password != "secret" || display != `CORP\svc_backup` || domain != "CORP" {
		t.Fatalf("plaintext realm got init=%+v display=%q domain=%q", init, display, domain)
	}

	init, display, domain, err = parseSMBCredential(&protocol.Credential{
		Type:     protocol.CredentialTypePlaintext,
		Username: `CONTOSO\alice`,
		Password: "pw",
	})
	if err != nil || init.User != "alice" || init.Domain != "CONTOSO" || display != `CONTOSO\alice` || domain != "CONTOSO" {
		t.Fatalf("DOMAIN\\user got init=%+v display=%q domain=%q err=%v", init, display, domain, err)
	}

	init, display, domain, err = parseSMBCredential(&protocol.Credential{
		Type:     protocol.CredentialTypePlaintext,
		Username: "bob@corp.local",
		Password: "pw",
	})
	if err != nil || init.User != "bob" || init.Domain != "corp.local" || display != `corp.local\bob` || domain != "corp.local" {
		t.Fatalf("user@domain got init=%+v display=%q domain=%q err=%v", init, display, domain, err)
	}

	wantHash, _ := hex.DecodeString("8846f7eaee8fb117ad06bdd830b7586c")
	init, _, _, err = parseSMBCredential(&protocol.Credential{
		Type:     protocol.CredentialTypeHash,
		Username: "admin",
		Hash:     "8846f7eaee8fb117ad06bdd830b7586c",
	})
	if err != nil || !bytes.Equal(init.Hash, wantHash) {
		t.Fatalf("32-hex hash: err=%v hash=%x", err, init.Hash)
	}

	init, _, _, err = parseSMBCredential(&protocol.Credential{
		Type:     protocol.CredentialTypeHash,
		Username: "admin",
		Hash:     "aad3b435b51404eeaad3b435b51404ee:8846f7eaee8fb117ad06bdd830b7586c",
	})
	if err != nil || !bytes.Equal(init.Hash, wantHash) {
		t.Fatalf("LM:NT hash: err=%v hash=%x", err, init.Hash)
	}

	if _, _, _, err := parseSMBCredential(&protocol.Credential{
		Type:     protocol.CredentialTypeHash,
		Username: "admin",
		Hash:     "not-a-valid-hash",
	}); err == nil {
		t.Fatal("expected error for invalid hash")
	}
}

func TestSMBShareDirEntriesAndTaskIdentity(t *testing.T) {
	entries := shareDirEntries([]smbShareInfo{
		{Name: "Finance", Comment: "Department files"},
		{Name: "ADMIN$"},
	})
	if len(entries) != 2 {
		t.Fatalf("len(entries) = %d", len(entries))
	}
	if entries[0].Name != "Finance" || entries[0].Type != protocol.EntryDir || entries[0].Hidden {
		t.Fatalf("Finance entry = %+v", entries[0])
	}
	if !reflect.DeepEqual(entries[0].X, map[string]any{"comment": "Department files"}) {
		t.Fatalf("Finance X = %+v", entries[0].X)
	}
	if entries[1].Name != "ADMIN$" || !entries[1].Hidden {
		t.Fatalf("ADMIN$ entry = %+v", entries[1])
	}

	r := newTestRunner()
	taskID := bytes.Repeat([]byte{0x42}, 16)
	tk := &task{id: taskID}
	r.mu.Lock()
	r.tasks = append(r.tasks, tk)
	r.mu.Unlock()

	r.taskIdentity(tk, `CORP\svc_backup`, "CORP", "cred-123")
	r.write(tk, []byte("ok\n"), nil)
	r.end(tk, true, nil, "")

	items := r.outgoing()
	idIdx, resIdx := -1, -1
	for i, it := range items {
		switch v := it.(type) {
		case protocol.IdentityItem:
			idIdx = i
			if v.Scope != protocol.IdentityTask || v.How != protocol.IdentityNetwork || v.User != `CORP\svc_backup` || v.Domain != "CORP" || v.Credential != "cred-123" || !bytes.Equal(v.Task, taskID) {
				t.Fatalf("IdentityItem = %+v", v)
			}
		case protocol.ResultItem:
			if resIdx < 0 {
				resIdx = i
			}
		}
	}
	if idIdx < 0 || resIdx < 0 || idIdx >= resIdx {
		t.Fatalf("expected IdentityItem before ResultItem, got idIdx=%d resIdx=%d items=%+v", idIdx, resIdx, items)
	}
}

func makeSyntheticKirbi(t *testing.T, realm, user string, serverParts []string) []byte {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	encPart := messages.EncKrbCredPart{
		TicketInfo: []messages.KrbCredInfo{{
			Key:       types.EncryptionKey{KeyType: 18, KeyValue: bytes.Repeat([]byte{0xab}, 32)},
			PRealm:    realm,
			PName:     types.PrincipalName{NameType: 1, NameString: []string{user}},
			Flags:     types.NewKrbFlags(),
			AuthTime:  now,
			StartTime: now,
			EndTime:   now.Add(10 * time.Hour),
			RenewTill: now.Add(24 * time.Hour),
			SRealm:    realm,
			SName:     types.PrincipalName{NameType: 2, NameString: serverParts},
		}},
	}
	encBytes, err := asn1.Marshal(encPart)
	if err != nil {
		t.Fatalf("marshal EncKrbCredPart: %v", err)
	}
	encBytes = asn1tools.AddASNAppTag(encBytes, 29)
	tkt := messages.Ticket{
		TktVNO: 5,
		Realm:  realm,
		SName:  types.PrincipalName{NameType: 2, NameString: serverParts},
		EncPart: types.EncryptedData{
			EType:  18,
			Cipher: bytes.Repeat([]byte{0xcd}, 48),
		},
	}
	tktBytes, err := tkt.Marshal()
	if err != nil {
		t.Fatalf("marshal Ticket: %v", err)
	}
	type wireKRBCred struct {
		PVNO    int                 `asn1:"explicit,tag:0"`
		MsgType int                 `asn1:"explicit,tag:1"`
		Tickets []asn1.RawValue     `asn1:"explicit,tag:2"`
		EncPart types.EncryptedData `asn1:"explicit,tag:3"`
	}
	raw, err := asn1.Marshal(wireKRBCred{
		PVNO:    5,
		MsgType: 22,
		Tickets: []asn1.RawValue{{FullBytes: tktBytes}},
		EncPart: types.EncryptedData{
			EType:  0,
			Cipher: encBytes,
		},
	})
	if err != nil {
		t.Fatalf("marshal KRBCred: %v", err)
	}
	return asn1tools.AddASNAppTag(raw, 22)
}

func TestSMBKerberosTicketKirbiAndCCache(t *testing.T) {
	// 1. TGT .kirbi (base64-encoded): TargetSPN uses cifs/<host>.
	tgtKirbi := makeSyntheticKirbi(t, "CORP.LOCAL", "alice", []string{"krbtgt", "CORP.LOCAL"})
	init, display, realm, cleanup, err := buildSMBInitiator("filesrv.corp.local", &protocol.Credential{
		ID:     "cred-tgt",
		Type:   protocol.CredentialTypeTicket,
		Ticket: base64.StdEncoding.EncodeToString(tgtKirbi),
	})
	if err != nil {
		t.Fatalf("buildSMBInitiator TGT kirbi: %v", err)
	}
	defer cleanup()
	kinit, ok := init.(*smb2.Krb5Initiator)
	if !ok {
		t.Fatalf("expected *smb2.Krb5Initiator, got %T", init)
	}
	if kinit.TargetSPN != "cifs/filesrv.corp.local" || display != `CORP.LOCAL\alice` || realm != "CORP.LOCAL" {
		t.Fatalf("TGT initiator: spn=%q display=%q realm=%q", kinit.TargetSPN, display, realm)
	}

	// 2. CIFS TGS .kirbi (raw bytes) when dialing by IP: reuses TGS's SPN.
	tgsKirbi := makeSyntheticKirbi(t, "CORP.LOCAL", "svc_backup", []string{"cifs", "filesrv.corp.local"})
	init2, display2, realm2, cleanup2, err := buildSMBInitiator("10.10.10.2", &protocol.Credential{
		ID:     "cred-tgs",
		Type:   protocol.CredentialTypeTicket,
		Ticket: string(tgsKirbi),
	})
	if err != nil {
		t.Fatalf("buildSMBInitiator TGS kirbi: %v", err)
	}
	defer cleanup2()
	kinit2, ok := init2.(*smb2.Krb5Initiator)
	if !ok {
		t.Fatalf("expected *smb2.Krb5Initiator, got %T", init2)
	}
	if kinit2.TargetSPN != "cifs/filesrv.corp.local" || display2 != `CORP.LOCAL\svc_backup` || realm2 != "CORP.LOCAL" {
		t.Fatalf("TGS initiator: spn=%q display=%q realm=%q", kinit2.TargetSPN, display2, realm2)
	}

	// 3. Invalid ticket data returns a clear error.
	if _, _, _, _, err := buildSMBInitiator("filesrv", &protocol.Credential{
		Type:   protocol.CredentialTypeTicket,
		Ticket: "not-a-ticket",
	}); err == nil {
		t.Fatal("expected error for invalid ticket")
	}
}
