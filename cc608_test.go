package main

import (
	"encoding/hex"
	"strings"
	"testing"
)

func hexPairs(pairs [][2]byte) string {
	var s []string
	for _, p := range pairs {
		s = append(s, hex.EncodeToString(p[:]))
	}
	return strings.Join(s, " ")
}

// The bytes match the SCC file made by pycaption for the 17.3 test.
func TestCCTextMatchesSCC(t *testing.T) {
	got := hexPairs(ccText("So if you go to Philadelphia"))
	want := "d3ef 20e9 e620 79ef 7520 67ef 20f4 ef20 d068 e9ec 6164 e5ec 7068 e961"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestCCLoadAndShow(t *testing.T) {
	one := []string{"HELLO"}
	if got := hexPairs(ccLoad(one)); got != "9420 9420 94ae 94ae 94e0 94e0 c845 4c4c 4f80" {
		t.Errorf("load, one row: %s", got)
	}
	if got := hexPairs(ccShow(one)); got != "942f 942f" {
		t.Errorf("show, one row: %s", got)
	}
	two := []string{"HELLO", "THERE"}
	if got := hexPairs(ccLoad(two)); !strings.HasPrefix(got, "9420 9420 94ae 94ae 9440 9440 ") {
		t.Errorf("load, two rows starts on row 14: %s", got)
	}
	if got := hexPairs(ccShow(two)); !strings.HasPrefix(got, "94e0 94e0 ") || !strings.HasSuffix(got, " 942f 942f") {
		t.Errorf("show, two rows: %s", got)
	}
	full := []string{strings.Repeat("A", ccCols), strings.Repeat("B", ccCols)}
	if n, m := len(ccLoad(full)), len(ccShow(full)); n > ccMaxPair || m > ccMaxPair {
		t.Errorf("a full caption needs %d and %d pairs, more than one SEI holds", n, m)
	}
}

func TestCCSafe(t *testing.T) {
	cases := map[string]string{
		"Le café «très» bon…": `Le cafe "tres" bon...`,
		"L’été  à\tMontréal":  "L'ete a Montreal",
		"5 * 3_x {y} ~z":      "5 3x y z",
		"Ça marche — oui":     "Ca marche - oui",
		"Москва":              "",
	}
	for in, want := range cases {
		if got := ccSafe(in); got != want {
			t.Errorf("ccSafe(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCCWrap(t *testing.T) {
	rows := ccWrap("The prime minister said today that the new budget will be presented next week")
	for _, r := range rows {
		if len(r) > ccCols {
			t.Errorf("row %q is longer than %d", r, ccCols)
		}
	}
	if strings.Join(rows, " ") != "The prime minister said today that the new budget will be presented next week" {
		t.Errorf("rows lose words: %q", rows)
	}
	if rows := ccWrap(strings.Repeat("x", 40)); len(rows) != 2 || len(rows[0]) != ccCols {
		t.Errorf("a long word is cut: %q", rows)
	}
}

func TestInsertSEIBeforeFirstSlice(t *testing.T) {
	aud := []byte{0, 0, 0, 1, 0x09, 0xf0}
	sps := []byte{0, 0, 0, 1, 0x67, 1, 2}
	idr := []byte{0, 0, 1, 0x65, 9, 9}
	sei := ccSEI(ccShow([]string{"HI"}))
	au := append(append(append([]byte(nil), aud...), sps...), idr...)
	got, ok := insertSEI(au, sei)
	want := append(append(append(append([]byte(nil), aud...), sps...), sei...), idr...)
	if !ok || string(got) != string(want) {
		t.Errorf("got %x\nwant %x", got, want)
	}
	if _, ok := insertSEI(append(aud, sps...), sei); ok {
		t.Error("a unit with no slice must be left alone")
	}
}

func TestEmulationPrevent(t *testing.T) {
	if got := emulationPrevent([]byte{0, 0, 1, 0, 0, 0, 5}); hex.EncodeToString(got) != "0000030100000300"+"05" {
		t.Errorf("got %x", got)
	}
}
