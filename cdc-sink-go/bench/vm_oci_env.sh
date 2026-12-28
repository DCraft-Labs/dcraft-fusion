# sourced on the bench VM: points the sink at OCI Object Storage via the creds file (never printed)
set -a; . ~/.oci_s3.env; set +a
export S3_ACCESS_KEY="$KEY" S3_SECRET_KEY="$SECRET" S3_REGION=ap-mumbai-1
export S3_ENDPOINT=https://bm8i76dixfoz.compat.objectstorage.ap-mumbai-1.oraclecloud.com
unset KEY SECRET
