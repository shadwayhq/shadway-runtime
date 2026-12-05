variable "database_url" {
  type    = string
  default = getenv("SHADWAYD_MIGRATOR_DATABASE_URL")
}

locals {
  migrations = "file://shadwayd/migrations"
}

env "local" {
  url = var.database_url
  dev = "docker://postgres/16/dev"

  migration {
    dir              = local.migrations
    revisions_schema = "atlas"
    exec_order       = LINEAR
  }
}

env "gcp" {
  url = var.database_url

  migration {
    dir              = local.migrations
    revisions_schema = "atlas"
    exec_order       = LINEAR
  }
}
