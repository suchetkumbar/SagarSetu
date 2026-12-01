terraform {
  required_version = ">= 1.13.0" # OpenTofu: state encryption with variables

  required_providers {
    oci = {
      source  = "oracle/oci"
      version = "9.15.0"
    }
  }

  # The state holds the instance's metadata and network IDs; nothing here is a
  # credential, but it is encrypted anyway (OpenTofu native state encryption),
  # so a leaked or backed-up state file is useless without the passphrase.
  # The passphrase comes from TF_VAR_state_passphrase and never touches disk
  # in the repo. Losing it means re-importing the resources, not losing them.
  encryption {
    key_provider "pbkdf2" "state" {
      passphrase = var.state_passphrase
    }
    method "aes_gcm" "state" {
      keys = key_provider.pbkdf2.state
    }
    state {
      method   = method.aes_gcm.state
      enforced = true
    }
    plan {
      method   = method.aes_gcm.state
      enforced = true
    }
  }
}

# Credentials come from ~/.oci/config (API signing key outside the repo).
provider "oci" {
  config_file_profile = var.oci_profile
  region              = var.region
}
