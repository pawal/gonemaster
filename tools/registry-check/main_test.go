package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// registryCSV is the head of dns-sec-alg-numbers-1.csv with rows 17 to 23.
const registryCSV = `Number,Description,Mnemonic,"Zone
Signing",Reference
17,SM2 signing algorithm with SM3 hashing algorithm,SM2SM3,Y,[RFC 9563]
18,ML-DSA-44,MLDSA44,Y,[draft-westerbaan-dnssec-mldsa-03]
19,MTL-ML-DSA-44,MTLMLDSA44,Y,[draft-kaizer-dnsop-ml-dsa-mtl-dnssec-05]
20-22,Unassigned,,,
23,GOST R 34.10-2012,ECC-GOST12,Y,[RFC 9558]
`

func TestCompareReportsEachChangedRow(t *testing.T) {
	cases := []struct {
		name     string
		snapshot string
		want     []string
	}{
		{"same", registryCSV, nil},
		{"added", strings.Replace(registryCSV, "19,MTL-ML-DSA-44,MTLMLDSA44,Y,[draft-kaizer-dnsop-ml-dsa-mtl-dnssec-05]\n20-22", "19-22", 1),
			[]string{
				`algorithm 19: IANA added ["19" "MTL-ML-DSA-44" "MTLMLDSA44" "Y" "[draft-kaizer-dnsop-ml-dsa-mtl-dnssec-05]"]`,
				`algorithm 19-22: IANA removed ["19-22" "Unassigned" "" "" ""]`,
				`algorithm 20-22: IANA added ["20-22" "Unassigned" "" "" ""]`,
			}},
		{"changed", strings.Replace(registryCSV, "[RFC 9558]", "[RFC 9558]; [informational]", 1),
			[]string{`algorithm 23: IANA has ["23" "GOST R 34.10-2012" "ECC-GOST12" "Y" "[RFC 9558]"], the snapshot ["23" "GOST R 34.10-2012" "ECC-GOST12" "Y" "[RFC 9558]; [informational]"]`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := compare("algorithm", []byte(c.snapshot), []byte(registryCSV))
			if err != nil {
				t.Fatalf("compare: %v", err)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("compare =\n%q\nwant\n%q", got, c.want)
			}
		})
	}
}

func TestCompareRejectsAnEmptyRegistry(t *testing.T) {
	_, err := compare("digest", []byte(registryCSV), nil)
	if err == nil || err.Error() != "the digest registry: no rows" {
		t.Fatalf("err = %v, want the digest registry: no rows", err)
	}
}

func TestRunNamesTheSnapshotThatDiffers(t *testing.T) {
	dir := t.TempDir()
	write := func(name, data string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return path
	}
	digests := "Value,Description\n0,Reserved\n1,SHA-1\n"
	write(algorithmsFile, registryCSV)
	write(digestsFile, digests)
	opts := options{
		algorithms: write("current-algorithms.csv", registryCSV),
		digests:    write("current-digests.csv", digests+"2,SHA-256\n"),
		snapshots:  dir,
	}
	err := run(opts)
	if err == nil {
		t.Fatal("run: no error for a registry with a new row")
	}
	if !strings.Contains(err.Error(), `digest 2: IANA added ["2" "SHA-256"]`) {
		t.Errorf("err = %v, want the added digest row", err)
	}

	opts.digests = filepath.Join(dir, digestsFile)
	if err := run(opts); err != nil {
		t.Errorf("run with matching snapshots: %v", err)
	}
}
