terraform {
  required_version = ">= 1.7.0"
  backend "gcs" {}
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 6.0"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.6"
    }
    archive = {
      source  = "hashicorp/archive"
      version = "~> 2.7"
    }
  }
}

provider "google" {
  project = var.project_id
  region  = var.region
}

locals {
  deploy_apps = var.container_image != ""
  app_image   = var.app_image != "" ? var.app_image : var.container_image
  # RFC 5321 address-literal of the reserved Direct VPC NAT IP, or empty when
  # that NAT is counted out (use_cloud_nat = true). Empty is fail-closed in the
  # mailer and self-test (smtpsend).
  smtp_ehlo = length(google_compute_address.direct_vpc_nat) == 1 ? format("[%s]", google_compute_address.direct_vpc_nat[0].address) : ""
}
