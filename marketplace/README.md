# Packages for the cloud marketplaces

`build.py` makes, from the Helm chart, what AWS, Azure and Google Cloud ask for. `push.sh` looks for weak spots in the images and copies them to the marketplace's registry. **Neither submits a listing.** A person does that in the seller portal, after the lists below.

```sh
cp marketplace/listing.example.yaml marketplace/listing.yaml          # names from the seller portals, no passwords
python3 marketplace/build.py aws --listing marketplace/listing.yaml --out dist/aws --version 2.0.0
marketplace/push.sh dist/aws scan                                     # looks only
marketplace/push.sh dist/aws push                                     # sign in to the registry first
```

`build.py` changes a copy of the chart and stops when the package would be refused: an image from elsewhere, a password in the settings, a pod that may run as root or has no CPU request, a chart that does not render. The customer runs `secret.sh` once before the installation, so no password goes through a marketplace.

Not tried yet: the vendors' own tools and portals. No account exists. The rules below were read in the vendors' documentation on 2026-12-26.

## Before any listing

- [ ] **Newer images.** On 2026-12-26 `push.sh` would stop: of 13 images only `platform` and `lake-mcp` had no serious weak spot. AWS allows no known one, Azure none with a CVSS score of 7 or more.
- [ ] **A final version.** The product is an alpha. Azure takes only versions like `2.0.0`.
- [ ] **DuckDB** in the SQL gateway downloads four extensions when it starts. Azure forbids downloads at run time and AWS anything from outside. Put them into an image of our own, or leave the SQL gateway out. It is off by default.
- [ ] **Licence.** The repository has no LICENSE file and no end user agreement. Google asks for a LICENSE in a public repository. Check the licences of Redis, Nessie, Trino, DuckDB, QueryFlux and agentgateway for passing them on.
- [ ] **Legal and tax:** a company, a bank account, tax forms.
- [ ] **Billing.** See "Being paid by use". A listing where the customer brings a licence (BYOL) needs none, but then we need a way to sell and check licences.

## AWS

1. [ ] Seller account with bank account and tax form. India: GSTIN and PAN, an AWS account outside any organisation, payment in rupees. The guide says that sellers in India sell to buyers in India only. Ask AWS whether another entity is needed for the rest of the world. [India](https://docs.aws.amazon.com/marketplace/latest/userguide/getting-started-seller-india.html)
2. [ ] Fee: 20 % for public container offers; 3 % or less for private ones. [Fees](https://docs.aws.amazon.com/marketplace/latest/userguide/listing-fees.html)
3. [ ] BYOL and free editions need a paid version within 90 days. [Rules](https://docs.aws.amazon.com/marketplace/latest/userguide/container-product-policies.html)
4. [ ] Create the product, and one repository per line of `images.txt`, plus `fusion-cdc` for the chart (its name must be the chart's).
5. [ ] `build.py aws`, then `push.sh … push`. Tags cannot be changed later, so every try needs a new version.
6. [ ] Add a version with the Helm delivery option. `portal.txt` has the settings (15 at most) and the usage text.
7. [ ] Test in "Limited" state, submit. Review: 3 to 5 working days. [Steps](https://docs.aws.amazon.com/marketplace/latest/userguide/container-product-getting-started.html)

## Azure

1. [ ] Partner Center account, and a container registry in the same tenant. Give the app `32597670-3e15-4def-8851-614ff48c1efa` the right `acrpull` on it and register `Microsoft.PartnerCenterIngestion`. [Technical rules](https://learn.microsoft.com/en-us/partner-center/marketplace-offers/azure-container-technical-assets-kubernetes)
2. [ ] Ask Microsoft whether publishers in India are paid out; the pages do not say. Fee: 3 %, none for BYOL. [Fees](https://learn.microsoft.com/en-us/partner-center/marketplace-offers/marketplace-commercial-transaction-capabilities-and-considerations)
3. [ ] `build.py azure`, `push.sh … push`.
4. [ ] In the folder of the package, start `mcr.microsoft.com/container-package-app:latest`, sign in, run `cpa verify` and `cpa buildbundle`. The documentation spells one name in `manifest.yaml` in two ways (`clusterArmTemplate`, `clusterARMTemplate`); we use that of Microsoft's example.
5. [ ] The form takes an existing AKS cluster; it does not make a new one.
6. [ ] Preview for up to 10 subscriptions, then certification. Only Intel nodes (amd64).
7. [ ] Billing per pod or core counts pods with a label. The chart's pods have it. The committers that the control plane starts itself do not, so they would not be billed.

## Google Cloud

1. [ ] Partner Network, vendor agreement, project (Google recommends an ID that ends in `-public`), Producer Portal. India is on the list of countries that are paid, in US dollars.
2. [ ] Fee: 3 % for standard offers. [Schedule](https://cloud.google.com/terms/marketplace-revenue-share-schedule)
3. [ ] Google hosts products "primarily on Google Cloud". Ours runs in the customer's cluster: ask first whether that pattern is approved.
4. [ ] We use the deployer, because it allows BYOL. The newer way with Terraform allows only free or paid by use.
5. [ ] `build.py google`, `push.sh … push`. It also builds the deployer.
6. [ ] `mpdev /scripts/verify --deployer=<registry>/deployer:<version>` on a test cluster. The package brings a throw-away database and a test pod for this.
7. [ ] Submit prices (up to 4 working days), details, images. Reviews can take two weeks. [Kubernetes apps](https://docs.cloud.google.com/marketplace/docs/partners/kubernetes/create-app-package)
8. [ ] Committers started by the control plane do not carry the label `goog-partner-solution`.

## Being paid by use

**Not built.** The product counts rows, tables, connections, seats and modules per customer (`control-plane/app/services/platform/usage.py`), and sends nothing. A sender would run once an hour, take `sum(usage_rows.rows_written)` of the day and report what is new since the last report that was accepted. It has to keep that number, repeat a failed report, and raise an alert before the vendor's limit.

| | AWS | Azure | Google Cloud |
|---|---|---|---|
| Call | `MeterUsage` | `POST marketplaceapi.microsoft.com/api/usageEvent` | Google's agent beside the pod, `POST localhost:4567/report` |
| How often | once an hour at most | one event per hour and dimension, 24 hours back at most | any time; the agent collects |
| Sign-in | IAM role of the service account (IRSA) with `AWSMarketplaceMeteringRegisterUsage`; no Pod Identity | the managed identity of the extension | the secret that Google makes at the installation |
| Refused start | `DryRun` at the start; the pod must stop when it fails | – | – |

Prices by contract (AWS) use `CheckoutLicense` of License Manager instead, every 15 minutes.
