#!/usr/bin/env bash
# Looks for weak spots in the images of a package, and copies them to the marketplace's registry.
#
#   marketplace/push.sh dist/aws scan     looks only (needs trivy)
#   marketplace/push.sh dist/aws push     looks, then copies images and chart. Sign in to the registry first
#
# It never submits a listing: a person does that in the seller portal.
set -euo pipefail

package=${1:-} what=${2:-}
if ! [ -f "$package/images.txt" ] || ! [[ $what =~ ^(scan|push)$ ]]; then
  echo "Usage: marketplace/push.sh <folder made by build.py> scan|push" >&2
  exit 2
fi
value() { sed -n "s/^$1=//p" "$package/package.txt"; }
cloud=$(value cloud) version=$(value version) registry=$(value registry) service=$(value service)

# The exact image is fixed once, so that what was looked at is what is copied.
fixed=() weak=()
while read -r source target; do
  digest=$(docker buildx imagetools inspect "$source" </dev/null | sed -n 's/^Digest: *//p')
  [[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "$source: no digest" >&2; exit 1; }
  name=${source%%@*}
  exact=${name%:*}@$digest
  echo "== $source"
  code=0
  trivy image --quiet --platform linux/amd64 --severity HIGH,CRITICAL --exit-code 3 "$exact" </dev/null || code=$?
  case $code in
    0) ;;
    3) weak+=("$source") ;;
    *) echo "$source could not be looked at" >&2; exit 1 ;;
  esac
  fixed+=("$exact $target")
done <"$package/images.txt"

if [ ${#weak[@]} -gt 0 ]; then
  echo "Serious weak spots, so nothing was copied: ${weak[*]}" >&2
  exit 1
fi
[ "$what" = push ] || { echo "No serious weak spots in ${#fixed[@]} images."; exit 0; }

note="com.googleapis.cloudmarketplace.product.service.name=services/$service"
for pair in "${fixed[@]}"; do
  source=${pair% *} target=${pair#* }
  case $cloud in
    aws) docker buildx imagetools create --tag "$target" "$source" ;; # as it is, for Intel and ARM
    azure) echo "FROM $source" | docker buildx build --platform linux/amd64 --provenance=false --tag "$target" --push - ;;
    google) echo "FROM $source" | docker buildx build --platform linux/amd64 --provenance=false --annotation "manifest:$note" \
      --tag "$target" --tag "${target%:*}:${version%.*}" --push - ;;
  esac
done

case $cloud in
  aws) helm push "$package/fusion-cdc-$version.tgz" "oci://${registry}" ;;
  azure) echo "Images are copied. Next, in Microsoft's packaging tool: cpa verify, then cpa buildbundle (marketplace/README.md)." ;;
  google) docker buildx build --platform linux/amd64 --provenance=false --annotation "manifest:$note" \
    --tag "$registry/deployer:$version" --tag "$registry/deployer:${version%.*}" --push "$package" ;;
esac
echo "Copied to $registry. Nothing was submitted: that is done by a person in the seller portal."
