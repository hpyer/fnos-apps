package clash

import "strings"

const (
	geoBase       = "https://testingcf.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/"
	legacyGeoBase = "https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/"
)

var geoFallbackBases = []string{
	"https://fastly.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/",
	"https://cdn.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/",
	"https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/",
}

// ModelURLs maps Smart model sizes to release download URLs.
var ModelURLs = map[string]string{
	"standard": "https://github.com/vernesong/mihomo/releases/download/LightGBM-Model/Model.bin",
	"middle":   "https://github.com/vernesong/mihomo/releases/download/LightGBM-Model/Model-middle.bin",
	"large":    "https://github.com/vernesong/mihomo/releases/download/LightGBM-Model/Model-large.bin",
}

// ModelLabels maps Smart model IDs to Chinese display labels.
var ModelLabels = map[string]string{
	"standard": "标准模型",
	"middle":   "中等模型",
	"large":    "大型模型",
}

// ModelOrder preserves display order of Smart model options.
var ModelOrder = []string{"standard", "middle", "large"}

// DatasetDef describes an external geodata or Smart model asset.
type DatasetDef struct {
	Key         string
	Name        string
	Filename    string
	URL         string
	Description string
	Model       bool
}

// Datasets lists all managed external datasets in UI order.
var Datasets = []DatasetDef{
	{Key: "geoip", Name: "GeoIP 数据库", Filename: "GeoIP.dat", URL: geoBase + "geoip.dat", Description: "GEOIP 规则数据"},
	{Key: "geosite", Name: "GeoSite 数据库", Filename: "GeoSite.dat", URL: geoBase + "geosite.dat", Description: "GEOSITE 域名分类数据"},
	{Key: "country", Name: "Country MMDB", Filename: "Country.mmdb", URL: geoBase + "country.mmdb", Description: "传统 GeoIP country 数据库"},
	{Key: "asn", Name: "ASN 数据库", Filename: "ASN.mmdb", URL: geoBase + "GeoLite2-ASN.mmdb", Description: "ASN / IP 归属数据"},
	{Key: "model", Name: "Smart 模型", Filename: "Model.bin", URL: ModelURLs["standard"], Description: "Smart 版内核使用的 LightGBM 模型", Model: true},
}

// LegacyDatasetFilenames maps older lowercase/alternative filenames to Linux mihomo canonical names.
var LegacyDatasetFilenames = map[string]string{
	"geoip.dat":         "GeoIP.dat",
	"geosite.dat":       "GeoSite.dat",
	"country.mmdb":      "Country.mmdb",
	"GeoLite2-ASN.mmdb": "ASN.mmdb",
}

// FindDataset returns the DatasetDef for key, if known.
func FindDataset(key string) (DatasetDef, bool) {
	for _, d := range Datasets {
		if d.Key == key {
			return d, true
		}
	}
	return DatasetDef{}, false
}

// DatasetDefaults returns default URLs for every managed dataset key.
func DatasetDefaults() map[string]string {
	out := make(map[string]string, len(Datasets))
	for _, d := range Datasets {
		out[d.Key] = d.URL
	}
	return out
}

// DatasetDownloadCandidates returns ordered fallback URLs for default Geo dataset URLs.
func DatasetDownloadCandidates(primaryURL string) []string {
	list := []string{}
	seen := map[string]bool{}
	add := func(u string) {
		if u != "" && !seen[u] {
			seen[u] = true
			list = append(list, u)
		}
	}
	add(primaryURL)
	if strings.HasPrefix(primaryURL, geoBase) {
		asset := strings.TrimPrefix(primaryURL, geoBase)
		for _, base := range geoFallbackBases {
			add(base + asset)
		}
	}
	return list
}

// NormalizeDatasetURLs merges persisted URLs with defaults and migrates untouched legacy GitHub geo defaults to jsDelivr.
func NormalizeDatasetURLs(urls map[string]string) map[string]string {
	merged := DatasetDefaults()
	for k, v := range urls {
		merged[k] = v
	}
	for _, d := range Datasets {
		if d.Model {
			continue
		}
		if v := merged[d.Key]; strings.HasPrefix(v, legacyGeoBase) {
			merged[d.Key] = geoBase + strings.TrimPrefix(v, legacyGeoBase)
		}
	}
	return merged
}
