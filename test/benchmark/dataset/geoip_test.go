package dataset

import (
	"bytes"
	"net/netip"
	"path/filepath"
	"testing"

	"github.com/oschwald/maxminddb-golang/v2"
)

func openGeoIP(t *testing.T, dir, name string, views int) *maxminddb.Reader {
	t.Helper()
	db, err := maxminddb.Open(filepath.Join(dir, name+".mmdb"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if db.Metadata.DatabaseType != name || db.Metadata.BuildEpoch != 1704067200 {
		t.Errorf("%s: unexpected metadata: %+v", name, db.Metadata)
	}
	next := netip.AddrFrom4([4]byte{192, 0, 2, byte(views * 16)})
	if result := db.Lookup(next); result.Err() != nil || result.Found() {
		t.Errorf("%s: expected no record for %s, got %v (error: %v)", name, next, result.Prefix(), result.Err())
	}
	return db
}

func TestGeoIPViewSubnets(t *testing.T) {
	want := []string{"TW", "JP", "US", "DE", "AU", "SG", "CA"}
	for _, views := range []int{2, 7} {
		dir := t.TempDir()
		if err := writeGeoIP(dir, views); err != nil {
			t.Fatal(err)
		}
		countries := openGeoIP(t, dir, "GeoLite2-Country", views)
		asns := openGeoIP(t, dir, "GeoLite2-ASN", views)
		for i, country := range want[:views] {
			ip := netip.AddrFrom4([4]byte{192, 0, 2, byte(i * 16)})
			prefix := netip.PrefixFrom(ip, 28)
			c, a := countries.Lookup(ip), asns.Lookup(ip)
			var iso string
			var asn uint32
			if err := c.DecodePath(&iso, "country", "iso_code"); err != nil {
				t.Fatal(err)
			}
			if err := a.DecodePath(&asn, "autonomous_system_number"); err != nil {
				t.Fatal(err)
			}
			if iso != country || c.Prefix() != prefix {
				t.Errorf("country: got %s %q, want %s %q", c.Prefix(), iso, prefix, country)
			}
			if asn != uint32(64496+i) || a.Prefix() != prefix {
				t.Errorf("ASN: got %s %d, want %s %d", a.Prefix(), asn, prefix, 64496+i)
			}
		}
	}
}

func TestGeoIPReproducible(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	for _, dir := range []string{first, second} {
		if err := writeGeoIP(dir, 7); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"GeoLite2-Country.mmdb", "GeoLite2-ASN.mmdb"} {
		if !bytes.Equal(readFile(t, first, name), readFile(t, second, name)) {
			t.Errorf("%s: identical view counts produced different bytes", name)
		}
	}
}
