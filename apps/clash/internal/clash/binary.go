package clash

import (
	"encoding/binary"
	"io"
	"os"
	"regexp"
)

var (
	coreVersionRe = regexp.MustCompile(`\bv?(\d+\.\d+\.\d+)\b`)
	smartFlavorRe = regexp.MustCompile(`(?i)smart`)
	metaFlavorRe  = regexp.MustCompile(`(?i)mihomo|clash\.meta|MetaCubeX`)
)

// ELFArchitecture returns "x86_64" or "arm64" if file is a 64-bit little-endian Linux ELF binary.
func ELFArchitecture(file string) string {
	f, err := os.Open(file)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 20)
	if _, err := io.ReadFull(f, head); err != nil {
		return ""
	}
	if head[0] != 0x7f || head[1] != 'E' || head[2] != 'L' || head[3] != 'F' || head[4] != 2 || head[5] != 1 {
		return ""
	}
	switch binary.LittleEndian.Uint16(head[18:20]) {
	case 62:
		return "x86_64"
	case 183:
		return "arm64"
	default:
		return ""
	}
}

// ParseCoreVersion extracts x.y.z from `mihomo -v` output.
func ParseCoreVersion(output string) string {
	m := coreVersionRe.FindStringSubmatch(output)
	if m == nil {
		return ""
	}
	return m[1]
}

// CoreFlavor identifies the mihomo build flavor from version output.
func CoreFlavor(output string) string {
	if smartFlavorRe.MatchString(output) {
		return "Smart"
	}
	if metaFlavorRe.MatchString(output) {
		return "MetaCubeX"
	}
	return ""
}
