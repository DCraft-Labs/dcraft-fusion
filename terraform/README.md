# Terraform provider for DCraft

Resources: `dcraft_source`, `dcraft_destination`, `dcraft_connection`, `dcraft_module`, `dcraft_policy`,
`dcraft_table_rule`, `dcraft_column_tag`, `dcraft_comparison`. See [examples/main.tf](examples/main.tf).

- **Install:** `./build.sh 2.0.0`, then copy `dist/terraform.local` to `~/.terraform.d/plugins/`. The provider is in no
  public registry.
- **Sign-in:** `DCRAFT_URL`, `DCRAFT_USER`, `DCRAFT_PASSWORD`. Use a user of its own with only the rights it needs.
- **Secrets** go into `secrets`. They are sent to DCraft and kept in no plan and no state, which needs Terraform 1.11.
  A secret in `settings` is refused.
- **Take over what is there:** `terraform import dcraft_source.shop shop`. The id is the name; for a policy
  `module/name`, for a column tag `schema.table.column`, for a comparison `connection/schema.table`.
- **What it does not do:** table rules, column tags and modules cannot be deleted in DCraft, so `terraform destroy` only
  forgets them and says so. Not covered: users, roles, customers, single sign-on, alerts, data contracts, legal holds,
  erasures, residency regions and licences.
- **Tests:** `go test ./...` speaks the plugin protocol without the program `terraform`.
  `control-plane/tests/connect_live/test_terraform.py` runs the same against a real API.
