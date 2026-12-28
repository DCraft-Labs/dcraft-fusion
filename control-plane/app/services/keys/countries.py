"""The country of a cloud region. Only regions listed here have one; for others a person has to say it."""
from __future__ import annotations

import re
from typing import Dict, Optional

# By provider: AWS, Google, Azure. "EU" stands for several countries of the European Union.
_LISTS = {
    "aws_kms": """IN ap-south-1 ap-south-2;DE eu-central-1 eusc-de-east-1;CH eu-central-2;IE eu-west-1;GB eu-west-2;FR eu-west-3;IT eu-south-1;
        ES eu-south-2;SE eu-north-1;US us-east-1 us-east-2 us-west-1 us-west-2 us-gov-east-1 us-gov-west-1;CA ca-central-1 ca-west-1;BR sa-east-1;
        MX mx-central-1;SG ap-southeast-1;AU ap-southeast-2 ap-southeast-4;ID ap-southeast-3;MY ap-southeast-5;NZ ap-southeast-6;TH ap-southeast-7;
        JP ap-northeast-1 ap-northeast-3;KR ap-northeast-2;HK ap-east-1;TW ap-east-2;AE me-central-1;BH me-south-1;IL il-central-1;ZA af-south-1;
        CN cn-north-1 cn-northwest-1""",
    "gcp_kms": """IN asia-south1 asia-south2;EU europe eu eur4;BE europe-west1;GB europe-west2;DE europe-west3 europe-west10;NL europe-west4;CH europe-west6;
        IT europe-west8 europe-west12;FR europe-west9;FI europe-north1;SE europe-north2;PL europe-central2;ES europe-southwest1;
        US us us-central1 us-east1 us-east4 us-east5 us-south1 us-west1 us-west2 us-west3 us-west4;CA northamerica-northeast1 northamerica-northeast2;
        MX northamerica-south1;BR southamerica-east1;CL southamerica-west1;SG asia-southeast1;ID asia-southeast2;JP asia-northeast1 asia-northeast2;
        KR asia-northeast3;TW asia-east1;HK asia-east2;AU australia-southeast1 australia-southeast2;QA me-central1;SA me-central2;IL me-west1;ZA africa-south1""",
    "azure_kv": """IN centralindia southindia westindia jioindiawest jioindiacentral;NL westeurope;IE northeurope;DE germanywestcentral germanynorth;
        FR francecentral francesouth;SE swedencentral swedensouth;IT italynorth;ES spaincentral;PL polandcentral;AT austriaeast;CH switzerlandnorth switzerlandwest;
        NO norwayeast norwaywest;GB uksouth ukwest;US eastus eastus2 centralus northcentralus southcentralus westcentralus westus westus2 westus3;
        CA canadacentral canadaeast;BR brazilsouth brazilsoutheast;MX mexicocentral;SG southeastasia;HK eastasia;JP japaneast japanwest;KR koreacentral koreasouth;
        AU australiaeast australiasoutheast australiacentral;NZ newzealandnorth;AE uaenorth uaecentral;QA qatarcentral;IL israelcentral;ZA southafricanorth southafricawest""",
}
_COUNTRY: Dict[str, Dict[str, str]] = {
    provider: {region: group.split()[0] for group in text.split(";") for region in group.split()[1:]} for provider, text in _LISTS.items()}
# A Vault stands wherever its owner put it, so any of the names above is understood, and so is a country itself.
_COUNTRY["vault"] = {region: country for regions in _COUNTRY.values() for region, country in regions.items()}


def country_of(provider: str, region: Optional[str]) -> Optional[str]:
    text = (region or "").strip()
    if provider in ("vault", "azure_kv") and re.fullmatch(r"[A-Z]{2}", text):
        return text
    return _COUNTRY.get(provider, {}).get(re.sub(r"\s", "", text).lower())
