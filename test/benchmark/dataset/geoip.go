package dataset

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
)

var viewCountries = [...]string{"TW", "JP", "US", "DE", "AU", "SG", "CA"}

func viewSubnet(i int) string {
	return fmt.Sprintf("192.0.2.%d/28", i*16)
}

func writeGeoIP(dir string, views int) error {
	if views < 1 || views > len(viewCountries) {
		return fmt.Errorf("invalid GeoIP view count: %d", views)
	}
	for _, name := range []string{"GeoLite2-Country", "GeoLite2-ASN"} {
		if err := writeMMDB(dir, name, views); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	return nil
}

func writeMMDB(dir, name string, views int) error {
	writer, err := mmdbwriter.New(mmdbwriter.Options{
		DatabaseType:            name,
		IPVersion:               4,
		IncludeReservedNetworks: true,
		BuildEpoch:              1704067200, // Fixed at 2024-01-01 UTC for reproducible output.
	})
	if err != nil {
		return err
	}
	for i := range views {
		_, subnet, err := net.ParseCIDR(viewSubnet(i))
		if err != nil {
			return err
		}
		record := mmdbtype.Map{}
		if name == "GeoLite2-Country" {
			record["country"] = mmdbtype.Map{"iso_code": mmdbtype.String(viewCountries[i])}
		} else {
			// RFC 5398 reserves AS64496–AS64511 for documentation.
			record["autonomous_system_number"] = mmdbtype.Uint32(64496 + i)
		}
		if err := writer.Insert(subnet, record); err != nil {
			return err
		}
	}

	var buf bytes.Buffer
	if _, err := writer.WriteTo(&buf); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name+".mmdb"), buf.Bytes(), 0o644)
}
