package residency

import (
	"slices"
	"strings"

	"dcraft/platform/internal/policy"
)

// A rule names regions ("eu-central-1", "eu-*"), countries ("country:de") or groups of countries
// ("area:eea"). "not:" in front of any of them excludes it, also from what the others allow. Countries and groups need to know where a region is; a region that is not in this
// list, and is not a country code itself, belongs to no country and is not allowed by such a rule.

// regionsOf lists cloud regions by country. The names of AWS, Google Cloud, Azure and Oracle.
var regionsOf = map[string]string{
	"ae": "me-central-1 uaenorth uaecentral me-dubai-1 me-abudhabi-1",
	"at": "austriaeast",
	"au": "ap-southeast-2 ap-southeast-4 australia-southeast1 australia-southeast2 australiaeast australiasoutheast australiacentral australiacentral2 ap-sydney-1 ap-melbourne-1",
	"be": "europe-west1 belgiumcentral",
	"bh": "me-south-1",
	"br": "sa-east-1 southamerica-east1 brazilsouth brazilsoutheast sa-saopaulo-1 sa-vinhedo-1",
	"ca": "ca-central-1 ca-west-1 northamerica-northeast1 northamerica-northeast2 canadacentral canadaeast ca-montreal-1 ca-toronto-1",
	"ch": "eu-central-2 europe-west6 switzerlandnorth switzerlandwest eu-zurich-1",
	"cl": "southamerica-west1 sa-santiago-1 sa-valparaiso-1 chilecentral",
	"cn": "cn-north-1 cn-northwest-1 chinaeast chinaeast2 chinaeast3 chinanorth chinanorth2 chinanorth3",
	"co": "sa-bogota-1",
	"de": "eu-central-1 eusc-de-east-1 europe-west3 europe-west10 germanywestcentral germanynorth eu-frankfurt-1",
	"dk": "denmarkeast",
	"es": "eu-south-2 europe-southwest1 spaincentral eu-madrid-1 eu-madrid-3",
	"fi": "europe-north1",
	"fr": "eu-west-3 europe-west9 francecentral francesouth eu-paris-1 eu-marseille-1",
	"gb": "eu-west-2 europe-west2 uksouth ukwest uk-london-1 uk-cardiff-1",
	"hk": "ap-east-1 asia-east2 eastasia",
	"id": "ap-southeast-3 asia-southeast2 indonesiacentral ap-batam-1",
	"ie": "eu-west-1 northeurope",
	"il": "il-central-1 me-west1 israelcentral il-jerusalem-1",
	"in": "ap-south-1 ap-south-2 asia-south1 asia-south2 centralindia southindia westindia jioindiawest jioindiacentral ap-mumbai-1 ap-hyderabad-1",
	"it": "eu-south-1 europe-west8 europe-west12 italynorth eu-milan-1 eu-turin-1",
	"jp": "ap-northeast-1 ap-northeast-3 asia-northeast1 asia-northeast2 japaneast japanwest ap-tokyo-1 ap-osaka-1",
	"kr": "ap-northeast-2 asia-northeast3 koreacentral koreasouth ap-seoul-1 ap-chuncheon-1",
	"mx": "mx-central-1 northamerica-south1 mexicocentral mx-queretaro-1 mx-monterrey-1",
	"my": "ap-southeast-5 malaysiawest ap-kulai-2",
	"nl": "europe-west4 westeurope eu-amsterdam-1",
	"no": "norwayeast norwaywest",
	"nz": "ap-southeast-6 newzealandnorth",
	"pl": "europe-central2 polandcentral",
	"qa": "me-central1 qatarcentral",
	"sa": "me-central2 me-riyadh-1 me-jeddah-1",
	"se": "eu-north-1 europe-north2 swedencentral swedensouth eu-stockholm-1",
	"sg": "ap-southeast-1 asia-southeast1 southeastasia ap-singapore-1 ap-singapore-2",
	"th": "ap-southeast-7 asia-southeast3",
	"tw": "ap-east-2 asia-east1 taiwannorth",
	"us": "us us-east-1 us-east-2 us-west-1 us-west-2 us-gov-east-1 us-gov-west-1 " +
		"us-central1 us-east1 us-east4 us-east5 us-south1 us-west1 us-west2 us-west3 us-west4 " +
		"eastus eastus2 eastus3 centralus northcentralus southcentralus westcentralus westus westus2 westus3 usgovvirginia usgovarizona usgovtexas " +
		"us-ashburn-1 us-phoenix-1 us-sanjose-1 us-chicago-1",
	"za": "af-south-1 africa-south1 southafricanorth southafricawest af-johannesburg-1",
}

const (
	eu  = "at be bg cy cz de dk ee es fi fr gr hr hu ie it lt lu lv mt nl pl pt ro se si sk"
	eea = eu + " is li no"
)

// areas are groups of countries. "adequate" is the European Commission's list of countries with
// adequate protection as of December 2026, Brazil included (January 2026). The United States is on it only for companies that take
// part in the Data Privacy Framework, so it is left out. A person has to keep an eye on the list.
var areas = map[string][]string{
	"eu":       strings.Fields(eu),
	"eea":      strings.Fields(eea),
	"adequate": strings.Fields(eea + " ad ar br ca ch fo gb gg il im je jp kr nz uy"),
}

var countryOf = func() map[string]string {
	out := map[string]string{}
	for country, names := range regionsOf {
		for _, name := range strings.Fields(names) {
			out[name] = country
		}
	}
	return out
}()

// Country returns the country of a region in lower case, "eu" for places that are only known to be
// inside the European Union, or "" when it is not known.
func Country(region string) string {
	r := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(region)), "_", "-")
	for _, cloud := range []string{"aws-", "azure-", "gcp-", "oci-"} { // the way Snowflake writes them
		r = strings.TrimPrefix(r, cloud)
	}
	for _, name := range []string{r, strings.ReplaceAll(r, "-", "")} { // Snowflake writes west-europe
		if c := countryOf[name]; c != "" {
			return c
		}
	}
	if r == "eu" || (len(r) == 2 && r[0] >= 'a' && r[0] <= 'z' && r[1] >= 'a' && r[1] <= 'z') {
		return r
	}
	return ""
}

// Allows reports whether the patterns of a rule cover the region and none excludes it. A rule that
// only excludes allows everywhere else, as long as it is known where the region is.
func Allows(patterns []string, region string) bool {
	if strings.TrimSpace(region) == "" {
		return false
	}
	allowed, onlyExcludes := false, true
	for _, p := range patterns {
		p = strings.ToLower(strings.TrimSpace(p))
		if out, ok := strings.CutPrefix(p, "not:"); ok {
			if excluded(strings.TrimSpace(out), region) {
				return false
			}
			continue
		}
		onlyExcludes = false
		allowed = allowed || covers(p, region)
	}
	return allowed || (onlyExcludes && len(patterns) > 0)
}

// excluded is also true when it cannot be told: the region of an unknown country may be the one meant,
// and "eu" may be any country of the Union.
func excluded(p, region string) bool {
	country := Country(region)
	if name, ok := strings.CutPrefix(p, "country:"); ok {
		return len(name) != 2 || country == "" || name == country || country == "eu" && slices.Contains(areas["eu"], name)
	}
	if name, ok := strings.CutPrefix(p, "area:"); ok {
		return country == "" || len(areas[name]) == 0 || covers(p, region)
	}
	return p == "" || policy.Match(p, region)
}

func covers(p, region string) bool {
	if name, ok := strings.CutPrefix(p, "country:"); ok {
		return name != "" && name != "eu" && name == Country(region)
	}
	if name, ok := strings.CutPrefix(p, "area:"); ok {
		country := Country(region)
		// "eu" is the whole Union, so every area here that has all of it covers it too.
		return len(areas[name]) > 0 && (slices.Contains(areas[name], country) || country == "eu")
	}
	return policy.Match(p, region)
}
