terraform {
  required_version = ">= 1.11" # secrets that are kept in no state
  required_providers {
    dcraft = { source = "terraform.local/dcraft/dcraft" }
  }
}

# DCRAFT_URL, DCRAFT_USER and DCRAFT_PASSWORD are set outside.
provider "dcraft" {}

variable "shop_password" {
  type      = string
  sensitive = true
  ephemeral = true
}

variable "copy_password" {
  type      = string
  sensitive = true
  ephemeral = true
}

resource "dcraft_source" "shop" {
  name = "shop"
  type = "postgres"
  settings = {
    host          = "db.example.com"
    port          = 5432
    database_name = "shop"
    username      = "reader"
  }
  secrets         = { password = var.shop_password }
  secrets_version = 1 # raise it when the password changes
}

resource "dcraft_destination" "copy" {
  name = "copy"
  type = "postgresql"
  settings = {
    host          = "copy.example.com"
    port          = 5432
    database_name = "copy"
    schema_name   = "public"
    username      = "writer"
  }
  secrets = { password = var.copy_password }
}

resource "dcraft_connection" "shop" {
  name        = "shop to copy"
  source      = dcraft_source.shop.name
  destination = dcraft_destination.copy.name
  state       = "running"
  tables = [
    { schema = "public", table = "orders", to_schema = "public", to_table = "orders", keys = ["id"] },
    { schema = "public", table = "people", to_schema = "public", to_table = "people", keys = ["id"] },
  ]
}

resource "dcraft_column_tag" "email" {
  table  = "public.people"
  column = "email"
  tag    = "personal"
  kind   = "email"
}

resource "dcraft_table_rule" "people" {
  table           = "public.people"
  connection_name = dcraft_connection.shop.name
  person_key      = "id"
}
