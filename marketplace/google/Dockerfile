# The deployer: Google runs it in the customer's cluster to install the chart.
# The first line copies chart/ and schema.yaml from this folder.
FROM gcr.io/cloud-marketplace-tools/k8s/deployer_helm/onbuild
# Only for Google's check, never at a customer.
COPY data-test /data-test
