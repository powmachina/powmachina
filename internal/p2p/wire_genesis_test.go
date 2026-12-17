package p2p

import (
	"bytes"
	"testing"
)

func TestGenesisMsgRoundTrip(t *testing.T) {
	in := &GenesisMsg{Release: "v0.2.15"}
	for i := range in.ID {
		in.ID[i] = byte(i)
	}
	raw, err := in.Encode()
	if err != nil {
		t.Fatal(err)
	}
	out, err := DecodeGenesis(raw)
	if err != nil {
		t.Fatal(err)
	}
	if out.ID != in.ID || out.Release != in.Release {
		t.Fatalf("round trip gave %+v, expected %+v", out, in)
	}

	// An unstamped build sends an empty release; that is valid.
	raw, err = (&GenesisMsg{}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if out, err := DecodeGenesis(raw); err != nil || out.Release != "" {
		t.Fatalf("empty release: %+v, %v", out, err)
	}
}

func TestGenesisMsgRefusesMalformed(t *testing.T) {
	good, _ := (&GenesisMsg{Release: "v1.0.0"}).Encode()
	bad := map[string][]byte{
		"short":           good[:32],
		"length too long": append(append([]byte{}, good[:32]...), 7, 'v', '1'),
		"trailing bytes":  append(append([]byte{}, good...), 0),
		"over the limit":  append(append(make([]byte, 32), MaxReleaseBytes+1), bytes.Repeat([]byte{'a'}, MaxReleaseBytes+1)...),
		"control byte":    append(append(make([]byte, 32), 2), 'v', 0x01),
	}
	for name, p := range bad {
		if _, err := DecodeGenesis(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := (&GenesisMsg{Release: string(bytes.Repeat([]byte{'a'}, MaxReleaseBytes+1))}).Encode(); err == nil {
		t.Error("an over-long release was encoded")
	}
}

func FuzzDecodeGenesis(f *testing.F) {
	good, _ := (&GenesisMsg{Release: "v1.0.0"}).Encode()
	f.Add(good)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, p []byte) {
		g, err := DecodeGenesis(p)
		if err != nil {
			return
		}
		raw, err := g.Encode()
		if err != nil {
			t.Fatalf("a decoded message does not encode: %v", err)
		}
		if !bytes.Equal(raw, p) {
			t.Fatal("decode → encode is not the identity")
		}
	})
}
