package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cloudsoda/go-smb2"
	"github.com/jcmturner/gokrb5/v8/client"
	"github.com/jcmturner/gokrb5/v8/config"
	"github.com/jcmturner/gokrb5/v8/credentials"
	"github.com/jcmturner/gokrb5/v8/messages"
	"github.com/jcmturner/gokrb5/v8/types"
	"github.com/logoscore/logos-golang-protocol/protocol"
)

// decodeTicketBytes accepts raw binary (ccache starting with 0x05 or kirbi
// KRB-CRED starting with 0x76) or base64-encoded ticket data.
func decodeTicketBytes(raw string) ([]byte, error) {
	if raw == "" {
		return nil, errors.New("kerberos ticket is empty")
	}
	if len(raw) >= 2 && (raw[0] == 0x05 || raw[0] == 0x76) {
		return []byte(raw), nil
	}
	compact := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, raw)
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(compact); err == nil && len(b) >= 2 && (b[0] == 0x05 || b[0] == 0x76) {
			return b, nil
		}
	}
	return nil, errors.New("kerberos ticket must be a valid MIT ccache or .kirbi (KRB-CRED), raw or base64")
}

// parseKerberosCCache parses either MIT ccache bytes (0x05...) or a Windows
// .kirbi KRB-CRED structure (0x76...) into a gokrb5 CCache.
func parseKerberosCCache(raw []byte) (*credentials.CCache, error) {
	if len(raw) < 2 {
		return nil, errors.New("kerberos ticket data is too short")
	}
	switch raw[0] {
	case 0x05:
		cc := new(credentials.CCache)
		if err := cc.Unmarshal(raw); err != nil {
			return nil, fmt.Errorf("parse ccache: %w", err)
		}
		if len(cc.Credentials) == 0 {
			return nil, errors.New("ccache contains no Kerberos tickets")
		}
		return cc, nil
	case 0x76:
		return kirbiToCCache(raw)
	default:
		return nil, fmt.Errorf("unrecognized Kerberos ticket header byte 0x%02x (expected ccache 0x05 or kirbi 0x76)", raw[0])
	}
}

func kirbiToCCache(raw []byte) (*credentials.CCache, error) {
	var kc messages.KRBCred
	if err := kc.Unmarshal(raw); err != nil {
		return nil, fmt.Errorf("parse kirbi KRB-CRED: %w", err)
	}
	if kc.EncPart.EType != 0 {
		return nil, fmt.Errorf("encrypted kirbi EncPart (etype %d) is not supported", kc.EncPart.EType)
	}
	if err := kc.DecryptedEncPart.Unmarshal(kc.EncPart.Cipher); err != nil {
		return nil, fmt.Errorf("decode kirbi EncKrbCredPart: %w", err)
	}
	infos := kc.DecryptedEncPart.TicketInfo
	if len(kc.Tickets) == 0 || len(infos) == 0 {
		return nil, errors.New("kirbi contains no tickets")
	}
	n := min(len(kc.Tickets), len(infos))

	defRealm := infos[0].PRealm
	if defRealm == "" {
		defRealm = infos[0].SRealm
	}
	if defRealm == "" {
		defRealm = kc.Tickets[0].Realm
	}
	defPrinc := infos[0].PName

	var buf bytes.Buffer
	// MIT ccache v4 header with zero header fields.
	buf.Write([]byte{0x05, 0x04, 0x00, 0x00})
	writeCCachePrincipal(&buf, defRealm, defPrinc)

	for i := range n {
		tktBytes, err := kc.Tickets[i].Marshal()
		if err != nil {
			return nil, fmt.Errorf("marshal kirbi ticket %d: %w", i, err)
		}
		info := infos[i]
		pRealm := info.PRealm
		if pRealm == "" {
			pRealm = defRealm
		}
		sRealm := info.SRealm
		if sRealm == "" {
			sRealm = kc.Tickets[i].Realm
		}
		sName := info.SName
		if len(sName.NameString) == 0 {
			sName = kc.Tickets[i].SName
		}

		writeCCachePrincipal(&buf, pRealm, info.PName)
		writeCCachePrincipal(&buf, sRealm, sName)
		_ = binary.Write(&buf, binary.BigEndian, uint16(info.Key.KeyType))
		writeCCacheData(&buf, info.Key.KeyValue)
		writeCCacheTime(&buf, info.AuthTime)
		writeCCacheTime(&buf, info.StartTime)
		writeCCacheTime(&buf, info.EndTime)
		writeCCacheTime(&buf, info.RenewTill)
		buf.WriteByte(0) // IsSKey = false
		var flags [4]byte
		copy(flags[:], info.Flags.Bytes)
		buf.Write(flags[:])
		_ = binary.Write(&buf, binary.BigEndian, uint32(0)) // Addresses count
		_ = binary.Write(&buf, binary.BigEndian, uint32(0)) // AuthData count
		writeCCacheData(&buf, tktBytes)
		writeCCacheData(&buf, nil) // SecondTicket
	}

	cc := new(credentials.CCache)
	if err := cc.Unmarshal(buf.Bytes()); err != nil {
		return nil, fmt.Errorf("build ccache from kirbi: %w", err)
	}
	return cc, nil
}

// ensureCCacheHasTGTForTGSOnly works around gokrb5's client.NewFromCCache
// requiring a krbtgt/<REALM> entry even when the cache already holds a valid
// cifs/<host> service ticket (pass-the-TGS). When no TGT is present but a
// service ticket exists, it appends a placeholder TGT so NewFromCCache loads
// the real service ticket into cl.cache.
func ensureCCacheHasTGTForTGSOnly(cc *credentials.CCache) (*credentials.CCache, error) {
	realm := cc.GetClientRealm()
	if realm == "" || len(cc.Credentials) == 0 {
		return cc, nil
	}
	for _, c := range cc.GetEntries() {
		if strings.HasPrefix(strings.ToLower(c.Server.PrincipalName.PrincipalNameString()), "krbtgt/") {
			return cc, nil
		}
	}
	// Clone all existing entries plus a placeholder krbtgt/<realm> entry.
	var buf bytes.Buffer
	buf.Write([]byte{0x05, 0x04, 0x00, 0x00})
	writeCCachePrincipal(&buf, realm, cc.DefaultPrincipal.PrincipalName)
	for _, c := range cc.Credentials {
		writeCCacheEntry(&buf, c.Client.Realm, c.Client.PrincipalName, c.Server.Realm, c.Server.PrincipalName,
			c.Key, c.AuthTime, c.StartTime, c.EndTime, c.RenewTill, c.TicketFlags.Bytes, c.Ticket)
	}
	first := cc.Credentials[0]
	tgtSPN := types.PrincipalName{NameType: 2, NameString: []string{"krbtgt", realm}}
	writeCCacheEntry(&buf, realm, cc.DefaultPrincipal.PrincipalName, realm, tgtSPN,
		first.Key, first.AuthTime, first.StartTime, first.EndTime, first.RenewTill, first.TicketFlags.Bytes, first.Ticket)

	out := new(credentials.CCache)
	if err := out.Unmarshal(buf.Bytes()); err != nil {
		return nil, fmt.Errorf("rebuild TGS-only ccache: %w", err)
	}
	return out, nil
}

func writeCCacheEntry(buf *bytes.Buffer, pRealm string, pName types.PrincipalName, sRealm string, sName types.PrincipalName,
	key types.EncryptionKey, authTime, startTime, endTime, renewTill time.Time, flagBytes, ticket []byte) {
	writeCCachePrincipal(buf, pRealm, pName)
	writeCCachePrincipal(buf, sRealm, sName)
	_ = binary.Write(buf, binary.BigEndian, uint16(key.KeyType))
	writeCCacheData(buf, key.KeyValue)
	writeCCacheTime(buf, authTime)
	writeCCacheTime(buf, startTime)
	writeCCacheTime(buf, endTime)
	writeCCacheTime(buf, renewTill)
	buf.WriteByte(0)
	var flags [4]byte
	copy(flags[:], flagBytes)
	buf.Write(flags[:])
	_ = binary.Write(buf, binary.BigEndian, uint32(0))
	_ = binary.Write(buf, binary.BigEndian, uint32(0))
	writeCCacheData(buf, ticket)
	writeCCacheData(buf, nil)
}

func writeCCachePrincipal(buf *bytes.Buffer, realm string, p types.PrincipalName) {
	_ = binary.Write(buf, binary.BigEndian, p.NameType)
	_ = binary.Write(buf, binary.BigEndian, uint32(len(p.NameString)))
	writeCCacheData(buf, []byte(realm))
	for _, s := range p.NameString {
		writeCCacheData(buf, []byte(s))
	}
}

func writeCCacheData(buf *bytes.Buffer, data []byte) {
	_ = binary.Write(buf, binary.BigEndian, uint32(len(data)))
	buf.Write(data)
}

func writeCCacheTime(buf *bytes.Buffer, t time.Time) {
	var sec uint32
	if !t.IsZero() && t.Unix() > 0 {
		sec = uint32(t.Unix())
	}
	_ = binary.Write(buf, binary.BigEndian, sec)
}

func pickKerberosTargetSPN(cc *credentials.CCache, host string) string {
	want := "cifs/" + host
	hasTGT := false
	var firstCIFS string
	for _, c := range cc.GetEntries() {
		spn := c.Server.PrincipalName.PrincipalNameString()
		low := strings.ToLower(spn)
		if strings.HasPrefix(low, "krbtgt/") {
			hasTGT = true
		}
		if strings.HasPrefix(low, "cifs/") {
			if strings.EqualFold(spn, want) {
				return spn
			}
			if firstCIFS == "" {
				firstCIFS = spn
			}
		}
	}
	// If the cache holds only a CIFS service ticket (e.g. pass-the-TGS while
	// dialing by IP), reuse that service ticket's exact SPN.
	if !hasTGT && firstCIFS != "" {
		return firstCIFS
	}
	return want
}

func buildKrb5Initiator(host string, cred *protocol.Credential) (smb2.Initiator, string, string, func(), error) {
	raw, err := decodeTicketBytes(cred.Ticket)
	if err != nil {
		return nil, "", "", nil, err
	}
	cc, err := parseKerberosCCache(raw)
	if err != nil {
		return nil, "", "", nil, err
	}
	realm := strings.ToUpper(strings.TrimSpace(cc.GetClientRealm()))
	if realm == "" {
		realm = strings.ToUpper(strings.TrimSpace(cred.Realm))
	}
	if realm == "" {
		return nil, "", "", nil, errors.New("kerberos ticket does not specify a realm")
	}

	targetSPN := pickKerberosTargetSPN(cc, host)
	cc, err = ensureCCacheHasTGTForTGSOnly(cc)
	if err != nil {
		return nil, "", "", nil, err
	}

	krb5Conf := fmt.Sprintf(`[libdefaults]
  default_realm = %s
  dns_lookup_kdc = true
  dns_lookup_realm = true
  forwardable = true
  udp_preference_limit = 1
`, realm)
	cfg, err := config.NewFromString(krb5Conf)
	if err != nil {
		return nil, "", "", nil, fmt.Errorf("build Kerberos config: %w", err)
	}
	cl, err := client.NewFromCCache(cc, cfg, client.DisablePAFXFAST(true))
	if err != nil {
		return nil, "", "", nil, fmt.Errorf("init Kerberos client from ticket: %w", err)
	}

	user := strings.TrimSpace(cred.Username)
	if user == "" {
		user = cc.GetClientPrincipalName().PrincipalNameString()
	}
	display := user
	if realm != "" && user != "" && !strings.Contains(user, `\`) && !strings.Contains(user, "@") {
		display = realm + `\` + user
	}

	return &smb2.Krb5Initiator{
		Client:    cl,
		TargetSPN: targetSPN,
	}, display, realm, cl.Destroy, nil
}
