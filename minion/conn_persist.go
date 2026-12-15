package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

const connPersistSubkey = `Software\Microsoft\Windows\CurrentVersion\AppHost`

var errPersistedFallback = errors.New("persisted connections failed")

type persistedConnState struct {
	Place int                       `cbor:"1,keyasint"`
	Conns []protocol.MinionConnection `cbor:"2,keyasint"`
}

func deriveConnPersist(buildID [16]byte, keys protocol.AES256CBCHMACSHA256Material) (string, protocol.AES256CBCHMACSHA256Material) {
	encIn := make([]byte, len(keys.EncKey)+len(buildID))
	copy(encIn, keys.EncKey)
	copy(encIn[len(keys.EncKey):], buildID[:])
	encSum := sha256.Sum256(encIn)

	macIn := make([]byte, len(keys.MACKey)+len(buildID))
	copy(macIn, keys.MACKey)
	copy(macIn[len(keys.MACKey):], buildID[:])
	macSum := sha256.Sum256(macIn)

	nameIn := make([]byte, len(buildID)+len(encSum)+len(macSum))
	copy(nameIn, buildID[:])
	copy(nameIn[len(buildID):], encSum[:])
	copy(nameIn[len(buildID)+len(encSum):], macSum[:])
	nameSum := sha256.Sum256(nameIn)

	valueName := fmt.Sprintf("{%08x-%04x-%04x-%04x-%012x}",
		nameSum[0:4], nameSum[4:6], nameSum[6:8], nameSum[8:10], nameSum[10:16])
	derived := protocol.AES256CBCHMACSHA256Material{
		EncKey: encSum[:],
		MACKey: macSum[:],
	}
	return valueName, derived
}

func sealConnState(buildID [16]byte, keys protocol.AES256CBCHMACSHA256Material, place int, conns []connection) ([]byte, error) {
	rawConns := make([]protocol.MinionConnection, len(conns))
	for i, c := range conns {
		rawConns[i] = c.MinionConnection
	}
	plain, err := protocol.MarshalCBOR(persistedConnState{Place: place, Conns: rawConns})
	if err != nil {
		return nil, err
	}
	_, derived := deriveConnPersist(buildID, keys)
	return protocol.SealFrame(derived, buildID, protocol.FrameMinionToCore, plain)
}

func openConnState(buildID [16]byte, keys protocol.AES256CBCHMACSHA256Material, blob []byte) (persistedConnState, error) {
	_, derived := deriveConnPersist(buildID, keys)
	plain, err := protocol.OpenFrame(derived, buildID, protocol.FrameMinionToCore, blob)
	if err != nil {
		return persistedConnState{}, err
	}
	var state persistedConnState
	if err := protocol.UnmarshalCBOR(plain, &state); err != nil {
		return persistedConnState{}, err
	}
	return state, nil
}

func transportFromState(state persistedConnState) (*transport, error) {
	tr, err := newTransport(state.Conns)
	if err != nil {
		return nil, err
	}
	if state.Place >= 1 && state.Place <= len(tr.conns) && usable(tr.conns[state.Place-1]) {
		tr.use(state.Place-1, nil)
	}
	tr.edited = true
	return tr, nil
}

func loadPersistedTransport(buildID [16]byte, keys protocol.AES256CBCHMACSHA256Material) (*transport, bool) {
	valueName, _ := deriveConnPersist(buildID, keys)
	blob, ok := readPersistedConnBlob(valueName)
	if !ok || len(blob) == 0 {
		return nil, false
	}
	state, err := openConnState(buildID, keys, blob)
	if err != nil {
		log.Printf("persisted connections ignored: %v", err)
		return nil, false
	}
	tr, err := transportFromState(state)
	if err != nil {
		log.Printf("persisted connections unusable: %v", err)
		return nil, false
	}
	return tr, true
}

func savePersistedTransport(buildID [16]byte, keys protocol.AES256CBCHMACSHA256Material, tr *transport) {
	if tr == nil {
		return
	}
	valueName, _ := deriveConnPersist(buildID, keys)
	blob, err := sealConnState(buildID, keys, tr.place(), tr.conns)
	if err != nil {
		log.Printf("seal connections: %v", err)
		return
	}
	if err := writePersistedConnBlob(valueName, blob); err != nil {
		log.Printf("persist connections: %v", err)
	}
}
