# Chart.js 4.5.1

The offline report embeds `chart.umd.js` and the unmodified MIT `LICENSE.md`
from the official [`chart.js@4.5.1`](https://registry.npmjs.org/chart.js/4.5.1)
npm package. The only change to `dist/chart.umd.js` is removal of its final
`//# sourceMappingURL=chart.umd.js.map` line so developer tools do not request
a separate file. Both the Chart.js and bundled `@kurkle/color` notices remain.

## Reproduce and verify

Run in this directory with Bash. This checks the pinned npm `dist.integrity`
before extracting anything, then compares both assets byte for byte. No Node,
package installation, or build step is needed.

```bash
set -euo pipefail
registry=https://registry.npmjs.org/chart.js
sri='sha512-GIjfiT9dbmHRiYi6Nl2yFCq7kkwdkp1W/lp2J99rX0yo9tgJGn3lKQATztIjb5tVtevcBtIdICNWqlq5+E8/Pw=='
test "$(curl -fsS "$registry/4.5.1" | jq -er .dist.integrity)" = "$sri"
archive=$(mktemp ./chart.tgz.XXXXXX)
trap 'rm -f "$archive"' EXIT
curl -fsS "$registry/-/chart.js-4.5.1.tgz" -o "$archive"
test "sha512-$(openssl dgst -sha512 -binary "$archive" | openssl base64 -A)" = "$sri"
tar -xOzf "$archive" package/LICENSE.md | cmp - LICENSE.md
tar -xOzf "$archive" package/dist/chart.umd.js |
  awk '$0 != "//# sourceMappingURL=chart.umd.js.map"' | cmp - chart.umd.js
shasum -a 256 -c <<'SHA256'
84d0e233daba702b8f77d669d8c137cad36d441a10f200b6f2d3ab553bdfcf6b  chart.umd.js
41a84aa2caba645f966a18d9c2056b73e6d3a81d80bc0046bc0011a2634d4cce  LICENSE.md
SHA256
if LC_ALL=C grep -Eiq '</script|sourceMappingURL' chart.umd.js; then exit 1; fi
```
