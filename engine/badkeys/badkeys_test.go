package badkeys

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

func TestParseDNSKEYRSA(t *testing.T) {
	algo, keyData := loadDNSKEYVector(t, "dnssec-root-rsa.dnskey")
	if algo != 8 {
		t.Fatalf("unexpected algorithm in test vector: got %d want 8", algo)
	}

	parsed, err := ParseDNSKEY(algo, keyData)
	if err != nil {
		t.Fatalf("parse RSA DNSKEY: %v", err)
	}

	if parsed.Type != KeyTypeRSA {
		t.Fatalf("unexpected key type: got %v want %v", parsed.Type, KeyTypeRSA)
	}
	if parsed.E == nil || parsed.N == nil {
		t.Fatalf("expected RSA exponent and modulus to be set")
	}
	if parsed.E.Cmp(big.NewInt(65537)) != 0 {
		t.Fatalf("unexpected RSA exponent: got %s want 65537", parsed.E.String())
	}
	if parsed.N.BitLen() != 2048 {
		t.Fatalf("unexpected RSA modulus size: got %d bits want 2048", parsed.N.BitLen())
	}
	if parsed.Val.Cmp(parsed.N) != 0 {
		t.Fatalf("RSA Val should equal modulus N")
	}
}

func TestParseDNSKEYRSALargeExponent(t *testing.T) {
	algo, keyData := loadDNSKEYVector(t, "dnssec-rsa-large-e.dnskey")
	if algo != 8 {
		t.Fatalf("unexpected algorithm in test vector: got %d want 8", algo)
	}
	if len(keyData) < 3 {
		t.Fatalf("large exponent test vector unexpectedly short: %d bytes", len(keyData))
	}
	if keyData[0] != 0 || keyData[1] != 1 || keyData[2] != 128 {
		t.Fatalf("expected 3-byte RSA exponent length prefix 0x000180, got %02x %02x %02x", keyData[0], keyData[1], keyData[2])
	}

	parsed, err := ParseDNSKEY(algo, keyData)
	if err != nil {
		t.Fatalf("parse RSA large exponent DNSKEY: %v", err)
	}

	if parsed.Type != KeyTypeRSA {
		t.Fatalf("unexpected key type: got %v want %v", parsed.Type, KeyTypeRSA)
	}
	if len(parsed.E.Bytes()) != 384 {
		t.Fatalf("unexpected exponent byte length: got %d want 384", len(parsed.E.Bytes()))
	}
	if parsed.E.BitLen() <= 32 {
		t.Fatalf("expected exponent > 32 bits, got %d", parsed.E.BitLen())
	}
	if parsed.N.BitLen() != 4096 {
		t.Fatalf("unexpected RSA modulus size: got %d bits want 4096", parsed.N.BitLen())
	}
}

func TestParseDNSKEYOtherAlgorithms(t *testing.T) {
	t.Run("ECDSA_P256_Vector", func(t *testing.T) {
		algo, keyData := loadDNSKEYVector(t, "dnssec-p256-rfc6605.dnskey")
		if algo != 13 {
			t.Fatalf("unexpected algorithm in test vector: got %d want 13", algo)
		}

		parsed, err := ParseDNSKEY(algo, keyData)
		if err != nil {
			t.Fatalf("parse ECDSA P-256 DNSKEY: %v", err)
		}

		if parsed.Type != KeyTypeECDSA {
			t.Fatalf("unexpected key type: got %v want %v", parsed.Type, KeyTypeECDSA)
		}
		if parsed.Bits != 256 {
			t.Fatalf("unexpected key size: got %d bits want 256", parsed.Bits)
		}
		const wantX = "1a88c88615d437fbb8bf9e1942a1929f28562706ae6c2bd399e7b1bfb6d1e9e7"
		if got := parsed.Val.Text(16); got != wantX {
			t.Fatalf("unexpected P-256 X coordinate: got %s want %s", got, wantX)
		}
	})

	t.Run("ECDSA_P384_Synthetic", func(t *testing.T) {
		x := bytes.Repeat([]byte{0x11}, 48)
		y := bytes.Repeat([]byte{0x22}, 48)
		keyData := append(append([]byte{}, x...), y...)

		parsed, err := ParseDNSKEY(14, keyData)
		if err != nil {
			t.Fatalf("parse ECDSA P-384 DNSKEY: %v", err)
		}

		if parsed.Type != KeyTypeECDSA {
			t.Fatalf("unexpected key type: got %v want %v", parsed.Type, KeyTypeECDSA)
		}
		if parsed.Bits != 384 {
			t.Fatalf("unexpected key size: got %d bits want 384", parsed.Bits)
		}
		wantX := new(big.Int).SetBytes(x)
		if parsed.Val.Cmp(wantX) != 0 {
			t.Fatalf("unexpected P-384 X coordinate")
		}
	})

	t.Run("DSA_Synthetic", func(t *testing.T) {
		keyData := make([]byte, 213)
		keyData[0] = 0 // T
		wantY := new(big.Int).SetUint64(0x123456789abcdef)
		yBytes := wantY.Bytes()
		copy(keyData[len(keyData)-len(yBytes):], yBytes)

		parsed, err := ParseDNSKEY(3, keyData)
		if err != nil {
			t.Fatalf("parse DSA DNSKEY: %v", err)
		}

		if parsed.Type != KeyTypeDSA {
			t.Fatalf("unexpected key type: got %v want %v", parsed.Type, KeyTypeDSA)
		}
		if parsed.Bits != 512 {
			t.Fatalf("unexpected key size: got %d bits want 512", parsed.Bits)
		}
		if parsed.Val.Cmp(wantY) != 0 {
			t.Fatalf("unexpected DSA Y value: got %s want %s", parsed.Val.String(), wantY.String())
		}
	})

	t.Run("Ed25519_Synthetic", func(t *testing.T) {
		keyData := make([]byte, 32)
		for i := range keyData {
			keyData[i] = byte(i + 1)
		}

		parsed, err := ParseDNSKEY(15, keyData)
		if err != nil {
			t.Fatalf("parse Ed25519 DNSKEY: %v", err)
		}

		if parsed.Type != KeyTypeEdDSA {
			t.Fatalf("unexpected key type: got %v want %v", parsed.Type, KeyTypeEdDSA)
		}
		if parsed.Bits != 256 {
			t.Fatalf("unexpected key size: got %d bits want 256", parsed.Bits)
		}
		want := new(big.Int).SetBytes(keyData)
		if parsed.Val.Cmp(want) != 0 {
			t.Fatalf("unexpected Ed25519 value")
		}
	})

	t.Run("Ed448_Synthetic", func(t *testing.T) {
		keyData := make([]byte, 57)
		for i := range keyData {
			keyData[i] = byte(57 - i)
		}

		parsed, err := ParseDNSKEY(16, keyData)
		if err != nil {
			t.Fatalf("parse Ed448 DNSKEY: %v", err)
		}

		if parsed.Type != KeyTypeEdDSA {
			t.Fatalf("unexpected key type: got %v want %v", parsed.Type, KeyTypeEdDSA)
		}
		if parsed.Bits != 456 {
			t.Fatalf("unexpected key size: got %d bits want 456", parsed.Bits)
		}
		want := new(big.Int).SetBytes(keyData)
		if parsed.Val.Cmp(want) != 0 {
			t.Fatalf("unexpected Ed448 value")
		}
	})
}

func TestParseDNSKEYErrors(t *testing.T) {
	if _, err := ParseDNSKEY(99, []byte{1, 2, 3}); err == nil {
		t.Fatal("expected unsupported algorithm error")
	}
	if _, err := ParseDNSKEY(14, make([]byte, 95)); err == nil {
		t.Fatal("expected ECDSA P-384 length error")
	}
	if _, err := ParseDNSKEY(16, make([]byte, 56)); err == nil {
		t.Fatal("expected Ed448 length error")
	}
	if _, err := ParseDNSKEY(3, make([]byte, 212)); err == nil {
		t.Fatal("expected DSA length error")
	}
}

// rsaWire builds RSA DNSKEY key material with a three-octet exponent length (RFC 3110 section 2).
func rsaWire(e, n []byte) []byte {
	key := []byte{0, byte(len(e) >> 8), byte(len(e))}
	return append(append(key, e...), n...)
}

func TestParseDNSKEYRSAOctetBound(t *testing.T) {
	ff := func(n int) []byte { return bytes.Repeat([]byte{0xff}, n) }
	tests := []struct {
		name        string
		e, n        []byte
		wantErr     string
		notBelowMod bool
	}{
		{name: "exponent and modulus of 512 octets", e: ff(512), n: ff(512)},
		{name: "modulus of 513 octets", e: ff(3), n: ff(513), wantErr: "RSA modulus of 513 octets exceeds 512"},
		{name: "exponent of 513 octets below the modulus", e: append([]byte{0}, bytes.Repeat([]byte{1}, 512)...), n: ff(512), wantErr: "RSA exponent of 513 octets exceeds 512"},
		{name: "exponent of 513 octets over the modulus", e: ff(513), n: ff(256), wantErr: "RSA exponent of 513 octets exceeds 512: RSA exponent is not below the modulus", notBelowMod: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed, err := ParseDNSKEY(8, rsaWire(tt.e, tt.n))
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				if got := errors.Is(err, errExponentNotBelowModulus); got != tt.notBelowMod {
					t.Fatalf("errors.Is(err, errExponentNotBelowModulus) = %v, want %v", got, tt.notBelowMod)
				}
				return
			}
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if parsed.E.BitLen() != 4096 || parsed.N.BitLen() != 4096 {
				t.Fatalf("exponent and modulus bits = %d, %d, want 4096, 4096", parsed.E.BitLen(), parsed.N.BitLen())
			}
		})
	}
}

func TestCheckDNSKEYExponentOverBoundAndModulus(t *testing.T) {
	findings, err := CheckDNSKEY(8, rsaWire(bytes.Repeat([]byte{0xff}, 513), bytes.Repeat([]byte{0xff}, 256)), nil)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if want := []Finding{{Check: "rsainvalid"}}; !slices.Equal(findings, want) {
		t.Fatalf("findings = %v, want %v", findings, want)
	}
}

func TestBKHASH120KnownVectors(t *testing.T) {
	tests := []struct {
		name string
		val  int64
		want string
	}{
		{name: "one", val: 1, want: "4bf5122f344554c53bde2ebb8cd2b7"},
		{name: "three", val: 3, want: "084fed08b978af4d7d196a7446a86b"},
		{name: "rsa_e_65537", val: 65537, want: "85f90dfea1d8027e1463e5ca971a25"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hash := BKHASH120(big.NewInt(tc.val))
			got := hex.EncodeToString(hash[:])
			if got != tc.want {
				t.Fatalf("unexpected BKHASH120 for %d: got %s want %s", tc.val, got, tc.want)
			}
		})
	}
}

func TestBlocklistBinarySearch(t *testing.T) {
	type row struct {
		value    int64
		hashHex  string
		sourceID byte
	}

	rows := []row{
		{value: 12345, hashHex: "3514acf61732f662da19625f7fe781", sourceID: 2},
		{value: 67890, hashHex: "b87911af3bb7ba89d986b04cf23732", sourceID: 4},
		{value: 99999, hashHex: "e000eae56817e71461d7e09afee505", sourceID: 9},
	}
	sort.Slice(rows, func(i, j int) bool {
		return rows[i].hashHex < rows[j].hashHex
	})

	data := make([]byte, 0, len(rows)*blockSize)
	for _, row := range rows {
		hashBytes, err := hex.DecodeString(row.hashHex)
		if err != nil {
			t.Fatalf("decode test hash %q: %v", row.hashHex, err)
		}
		if len(hashBytes) != 15 {
			t.Fatalf("unexpected test hash length: got %d want 15", len(hashBytes))
		}
		data = append(data, hashBytes...)
		data = append(data, row.sourceID)
	}

	bl := &Blocklist{
		Data: data,
		Sources: map[int]string{
			2: "alpha",
			4: "beta",
		},
		Entries: len(rows),
	}

	found := bl.Check(big.NewInt(67890))
	if found == nil {
		t.Fatal("expected blocklist hit for value 67890")
	}
	if found.SourceID != 4 || found.SourceName != "beta" {
		t.Fatalf("unexpected blocklist result: got id=%d name=%q", found.SourceID, found.SourceName)
	}

	unknownSource := bl.Check(big.NewInt(99999))
	if unknownSource == nil {
		t.Fatal("expected blocklist hit for value 99999")
	}
	if unknownSource.SourceName != "id9" {
		t.Fatalf("unexpected fallback source name: got %q want id9", unknownSource.SourceName)
	}

	if miss := bl.Check(big.NewInt(11111)); miss != nil {
		t.Fatalf("expected blocklist miss for value 11111, got %+v", miss)
	}
}

func TestLoadBlocklistFromSystemDataDir(t *testing.T) {
	// Point XDG dirs at temp directories so the user-data step finds nothing
	// and the system-data step is the only source. This makes the test
	// independent of the host's ~/.local/share and of the badkeys_embed
	// build tag (system dirs are checked before embedded data).
	emptyHome := t.TempDir()
	sysRoot := t.TempDir()
	t.Setenv("XDG_DATA_HOME", emptyHome)
	t.Setenv("XDG_DATA_DIRS", sysRoot)

	blDir := filepath.Join(sysRoot, "gonemaster", "badkeys")
	if err := os.MkdirAll(blDir, 0o755); err != nil {
		t.Fatalf("mkdir blDir: %v", err)
	}

	// One 16-byte block: 15 zero bytes of hash + source id 1.
	block := make([]byte, blockSize)
	block[15] = 1
	if err := os.WriteFile(filepath.Join(blDir, "blocklist.dat"), block, 0o644); err != nil {
		t.Fatalf("write blocklist.dat: %v", err)
	}
	meta := []byte(`{"blocklists":[{"id":1,"name":"system-test-source"}]}`)
	if err := os.WriteFile(filepath.Join(blDir, "badkeysdata.json"), meta, 0o644); err != nil {
		t.Fatalf("write badkeysdata.json: %v", err)
	}

	bl, err := LoadBlocklist("")
	if err != nil {
		t.Fatalf("LoadBlocklist: %v", err)
	}
	if bl == nil {
		t.Fatal("expected blocklist loaded from system data dir, got nil")
	}
	if bl.Entries != 1 {
		t.Errorf("Entries: got %d want 1", bl.Entries)
	}
	if name, ok := bl.Sources[1]; !ok || name != "system-test-source" {
		t.Errorf("Sources[1]: got %q ok=%v want %q", name, ok, "system-test-source")
	}
}

// writeBlocklist writes n zero blocks of source 1 into dir.
func writeBlocklist(t *testing.T, dir string, n int) {
	t.Helper()
	data := make([]byte, n*blockSize)
	for i := range n {
		data[i*blockSize+15] = 1
	}
	if err := os.WriteFile(filepath.Join(dir, "blocklist.dat"), data, 0o644); err != nil {
		t.Fatalf("write blocklist.dat: %v", err)
	}
}

func TestLoaderReadsAChangedBlocklistOnly(t *testing.T) {
	dir := t.TempDir()
	writeBlocklist(t, dir, 1)
	var l Loader

	first, err := l.Load(dir)
	if err != nil || first == nil {
		t.Fatalf("first load: %v", err)
	}
	again, err := l.Load(dir)
	if err != nil || again != first {
		t.Fatalf("second load = %p, %v; want the cached %p", again, err, first)
	}
	if fresh, _ := LoadBlocklist(dir); fresh == first {
		t.Error("LoadBlocklist returned the Loader's copy")
	}

	writeBlocklist(t, dir, 3)
	changed, err := l.Load(dir)
	if err != nil || changed == first || changed.Entries != 3 {
		t.Fatalf("load after a change = %+v, %v; want a fresh blocklist of 3 entries", changed, err)
	}
}

func TestLoaderFromContext(t *testing.T) {
	l := new(Loader)
	if got := LoaderFromContext(WithLoader(t.Context(), l)); got != l {
		t.Errorf("LoaderFromContext = %p, want %p", got, l)
	}
	if got := LoaderFromContext(t.Context()); got == nil || got == l {
		t.Errorf("LoaderFromContext without a loader = %p, want a new one", got)
	}
}

func TestSystemDataDirsDefault(t *testing.T) {
	t.Setenv("XDG_DATA_DIRS", "")
	got := systemDataDirs()
	want := []string{"/usr/local/share", "/usr/share"}
	if len(got) != len(want) {
		t.Fatalf("unset: got %v want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("unset[%d]: got %q want %q", i, got[i], want[i])
		}
	}

	t.Setenv("XDG_DATA_DIRS", "/opt/share:/usr/share")
	got = systemDataDirs()
	if len(got) != 2 || got[0] != "/opt/share" || got[1] != "/usr/share" {
		t.Errorf("set: got %v want [/opt/share /usr/share]", got)
	}

	t.Setenv("XDG_DATA_DIRS", "::/opt/share::")
	got = systemDataDirs()
	if len(got) != 1 || got[0] != "/opt/share" {
		t.Errorf("with empty entries: got %v want [/opt/share]", got)
	}
}

func TestRSAChecks(t *testing.T) {
	t.Run("Fermat", func(t *testing.T) {
		// n = 1000003 * 1000033 (close primes).
		n := new(big.Int).SetInt64(1000036000099)
		if !checkFermat(n) {
			t.Fatal("expected Fermat check to detect close-prime modulus")
		}
		if checkFermat(big.NewInt(1000000007)) {
			t.Fatal("did not expect Fermat hit for control value")
		}
	})

	t.Run("Pattern", func(t *testing.T) {
		patternN := new(big.Int).SetBytes(bytes.Repeat([]byte{0xaa}, 17))
		if !checkPattern(patternN) {
			t.Fatal("expected pattern check to detect repeated bytes")
		}

		control := new(big.Int).SetBytes([]byte{
			0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef,
			0x10, 0x32, 0x54, 0x76, 0x98, 0xba, 0xdc, 0xfe,
			0x11, 0x22,
		})
		if checkPattern(control) {
			t.Fatal("did not expect pattern hit for control value")
		}
	})

	t.Run("ROCA", func(t *testing.T) {
		if !checkROCA(big.NewInt(65537)) {
			t.Fatal("expected ROCA check hit for known fingerprint value")
		}
		if checkROCA(big.NewInt(17)) {
			t.Fatal("did not expect ROCA hit for control value")
		}
	})

	t.Run("RSAInvalid", func(t *testing.T) {
		if !checkRSAInvalid(big.NewInt(101), big.NewInt(2)) {
			t.Fatal("expected invalid RSA when e < 3")
		}
		if !checkRSAInvalid(big.NewInt(101), big.NewInt(101)) {
			t.Fatal("expected invalid RSA when e >= n")
		}
		if checkRSAInvalid(big.NewInt(101), big.NewInt(17)) {
			t.Fatal("did not expect invalid RSA for valid parameters")
		}
	})

	t.Run("SmallFactors", func(t *testing.T) {
		if !checkSmallFactors(big.NewInt(21)) {
			t.Fatal("expected small factor detection for n=21")
		}

		control := new(big.Int).Mul(big.NewInt(65539), big.NewInt(65543))
		if checkSmallFactors(control) {
			t.Fatal("did not expect small factors for control value")
		}
	})

	t.Run("SmallD", func(t *testing.T) {
		// Synthetic Wiener-vulnerable RSA parameters.
		n := newBigFromDecimal("1000040000111")
		e := newBigFromDecimal("400015200029")
		if !checkSmallD(n, e) {
			t.Fatal("expected small d detection for synthetic vulnerable key")
		}

		if checkSmallD(n, big.NewInt(65537)) {
			t.Fatal("did not expect small d hit when e <= 32 bits")
		}
	})
}

func TestCheckDNSKEYCleanKeysAndBlocklist(t *testing.T) {
	rootAlgo, rootKey := loadDNSKEYVector(t, "dnssec-root-rsa.dnskey")
	findings, err := CheckDNSKEY(rootAlgo, rootKey, nil)
	if err != nil {
		t.Fatalf("check root RSA DNSKEY: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("expected no findings for clean root RSA key, got %+v", findings)
	}

	p256Algo, p256Key := loadDNSKEYVector(t, "dnssec-p256-rfc6605.dnskey")
	findings, err = CheckDNSKEY(p256Algo, p256Key, nil)
	if err != nil {
		t.Fatalf("check P-256 DNSKEY without blocklist: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("expected no findings for clean P-256 key without blocklist, got %+v", findings)
	}

	parsed, err := ParseDNSKEY(p256Algo, p256Key)
	if err != nil {
		t.Fatalf("parse P-256 DNSKEY for blocklist setup: %v", err)
	}
	hash := BKHASH120(parsed.Val)
	data := append(append([]byte{}, hash[:]...), byte(7))
	bl := &Blocklist{
		Data:    data,
		Sources: map[int]string{7: "rfc-example"},
		Entries: 1,
	}

	findings, err = CheckDNSKEY(p256Algo, p256Key, bl)
	if err != nil {
		t.Fatalf("check P-256 DNSKEY with blocklist: %v", err)
	}
	if len(findings) != 1 {
		t.Fatalf("expected exactly one blocklist finding, got %+v", findings)
	}
	if findings[0].Check != "blocklist" {
		t.Fatalf("unexpected finding check: got %q want blocklist", findings[0].Check)
	}
	if findings[0].BlocklistName != "rfc-example" {
		t.Fatalf("unexpected blocklist name: got %q want rfc-example", findings[0].BlocklistName)
	}
}

func loadDNSKEYVector(t *testing.T, name string) (uint8, []byte) {
	t.Helper()

	path := filepath.Join("testdata", name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	fields := strings.Fields(string(raw))
	if len(fields) < 4 {
		t.Fatalf("unexpected DNSKEY vector format in %s", path)
	}

	algoNum, err := strconv.Atoi(fields[2])
	if err != nil {
		t.Fatalf("parse algorithm from %s: %v", path, err)
	}

	keyB64 := strings.Join(fields[3:], "")
	keyData, err := base64.StdEncoding.DecodeString(keyB64)
	if err != nil {
		t.Fatalf("decode key material from %s: %v", path, err)
	}

	return uint8(algoNum), keyData
}

// Wiener vulnerable keys at real sizes, a sound key whose e is large, and a key with g of zero.
const (
	smallD1024N = "cdec712893e6e0e7f7a4f567d0eed420c2d1753bf53d94e536be1fe893da5164a0ae6287e08be416afdfba68694139066f92d3ad0461d549e350dd469bd95c92659a4c3fc19a2bdcaff8461a1a7eb74bcb736861c1cd574184c7f697d4491c24fccb089a2a0e08b76c1d3d01f8d1c30fbd6fbd1cec2ba4fa806c5c5cf0dd2e3f"
	smallD1024E = "c9e987ac0c187c242f608654df9c8dd2d6b76e0bf6f3fc4a0e21b4a569696c1bd1a70d3c1ad1b2220aa87ad71f62a9c8ec7fc93b77ba6ce868f2e25b3166bf188da6b61f48883cde3e844f10e2445e0dfebd2425cc5a45b3f29d5fc6995660378e43feb4caa18874c06031f5e4a6c6380b42229d8563dfbd70e44bb5a7c5588d"
	smallD2048N = "c7ce3416e7696c989779f1f4382cb8d3265aec8050dfefd5e49434029464f6daa25acf14ed2edd05ec82082d18bfb43baefa97a80cc21e9176b70eebfc3bc252f6f0f170abadf37a63f5ac8e9440bf9a7a3bf0af04379b5c1d0dae518c122e429f4e198889b5ea31fc6e123a408a0302e589c0d7225d7b1fef21171de2291ed690956b38a9b666b9f15fc5fa3e39bcc890fb15d2779d79e863dea09c583f3901d9b40b9bb57e2fd3dc81206262a37746fb38f95161aaddf150ad80afb3977308c2210a37f99ee110ad269ab96b579b7269b7981c3ffa21d6142293ce7bf0fb47bbc45fd7a8e5b7f1c9b26230c19f3738062f345682822873eff8d71edd4aa87b"
	smallD2048E = "9893323ce4996f93da4724b4f34e6e97cd26b81190e4acfbc8729788d3c513f299f1ac5429b24db7de9f75949e7b028cedd356728f71fdfec77390286afab842aa44b4dbc3fa5cdd74bab96fd7cddc36e4f101abeb0da59f745f08bd40fb725fe215183aaed6c01aacba914de7752b00fdf0655f55b7ec5099e7f11ff10295f6ed25b3a31d88aeaff620c4e1b26720917a6a81413afce3ffc7c2b58c258b30250090a6245c5c1e10d27baf07d6d3523c95feaba10903f35b76f8277f5830d6c001764647dc852c5a2cafa78b6848bfde3f5b20cae4af331834d357801c037f03d9db59438ea280e7f34cad6b15f92b7ed8d86c8e58bdf54069c5eff77cb2741b"
	largeE1024N = "88333463aeb2b00d0e802d3b33e4f5a29837c14f2892eba8d551a7a1c3cd7bee5d5790a16ee7c71788458dbdc41ad24c934ff0d1de4813fb60e0f048a7f7d03822cbc33fbb38a137c0c5c66ac8c1c83cea28189ce7739a83ab392072205dde196dca2ea418f6e8ed1ca922506ddb4de634f010164f872510ed6c38aafa201921"
	largeE1024E = "55558b47af7d3515512a882c729dea96ba1465e56feda0b796bc10ead5054012330a697e9b1046d54c6d315e2f05f5864a919024d613ca180dfad1ad2de0ae34c2a4d506a0389de01a68430b7034011d78383846154adf2f945470169ad953268865ecb36e6bf1e7a4b8c928f9913e9a6ddb31d5a6b82f607b2b492adba558c9"
	zeroG2046N  = "262d37b65b7bd5150f144dc7dbfa48d40be8d51fab57f811e9de071ed82247203cbd055aedf113b047141e7da3a1892ca54b0e49e765a0206cbb84cc8f457dfca27dfd420bd02a5cc6c2d1bfa624ff493c0517ca7492013ad112d4ccf58e38921ba6bef787a13a761e2c29823739e636edd53df17684421a2ef8e7e9a9710ea32dd060a64c78683632f477dc989b1eb83289d47560ea54a2160b455d786fc1c681c098a8e18791af3c59d72408e0b4e459e037ce7e00e215fbdf8bc7888caef1d2ecda8a21ee770df46a6da5dd1cc7da0b6f378f9ed0a288c75fad78cb75e9c6b4479f619836dcc575e53cbc82f54037e4d913cb256ae7081ad41d439740a329"
	zeroG2046E  = "98b4ded96def54543c51371f6fe923502fa3547ead5fe047a7781c7b60891c80f2f4156bb7c44ec11c5079f68e8624b2952c39279d968081b2ee13323d15f7f289f7f5082f40a9731b0b46fe9893fd24f0145f29d24804eb444b5333d638e2486e9afbde1e84e9d878b0a608dce798dbb754f7c5da110868bbe39fa6a5c43a898f5304ee6f6bb6495f9f1689508688e6532f05acd79e6b442e76ed6601b60a97fbc44ea491f70ed8f1f15dc112f984efd8cefc0015e2527b916f768e3be3db1b50d92bb488954427d28178e1b0cd41d6a8a910e67eb11133f4230a7608316084f59dc8074269086a9d6ae43d1477c2e74a1f64bbad8cab75c8f74cc7a8a4af5"
)

func TestCheckSmallDRealSizes(t *testing.T) {
	tests := []struct {
		name string
		n, e string
		want bool
	}{
		{name: "1024 bit modulus, 200 bit d", n: smallD1024N, e: smallD1024E, want: true},
		{name: "2048 bit modulus, 400 bit d", n: smallD2048N, e: smallD2048E, want: true},
		{name: "1024 bit modulus, full size d", n: largeE1024N, e: largeE1024E, want: false},
		{name: "2046 bit modulus, square test passes with zero g", n: zeroG2046N, e: zeroG2046E, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := checkSmallD(newBigFromHex(tt.n), newBigFromHex(tt.e)); got != tt.want {
				t.Fatalf("checkSmallD = %v, want %v", got, tt.want)
			}
		})
	}
}
