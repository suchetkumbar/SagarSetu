variable "state_passphrase" {
  description = "Passphrase for state and plan encryption (set TF_VAR_state_passphrase; at least 16 characters)."
  type        = string
  sensitive   = true

  validation {
    condition     = length(var.state_passphrase) >= 16
    error_message = "state_passphrase must be at least 16 characters."
  }
}

variable "oci_profile" {
  description = "Profile in ~/.oci/config holding the API signing key."
  type        = string
  default     = "DEFAULT"
}

variable "region" {
  description = "Home region (Always Free compute exists only there), e.g. ap-hyderabad-1."
  type        = string
}

variable "tenancy_ocid" {
  description = "Tenancy OCID (used for availability domains and the budget)."
  type        = string
}

variable "compartment_ocid" {
  description = "Compartment that holds every SagarSetu resource."
  type        = string
}

variable "admin_cidrs" {
  description = "CIDRs allowed to SSH to the node (your public IP as a /32). The Kubernetes API is never exposed; use an SSH tunnel."
  type        = list(string)

  validation {
    condition     = length(var.admin_cidrs) > 0 && alltrue([for c in var.admin_cidrs : c != "0.0.0.0/0" && can(cidrhost(c, 0))])
    error_message = "admin_cidrs must be valid CIDRs and must not include 0.0.0.0/0."
  }
}

variable "ssh_public_key_path" {
  description = "Path to the SSH public key installed for the ubuntu user (the private key stays outside the repo)."
  type        = string
}

variable "availability_domain_index" {
  description = "Which availability domain to use (0-based). Single-AD regions only have 0."
  type        = number
  default     = 0
}

# Always Free Ampere allowance used by this project: 2 OCPU / 12 GB (ADR-0009).
variable "ocpus" {
  type    = number
  default = 2
}

variable "memory_gb" {
  type    = number
  default = 12
}

variable "boot_volume_gb" {
  description = "Boot volume size. Always Free includes 200 GB of block storage in total."
  type        = number
  default     = 100

  validation {
    condition     = var.boot_volume_gb >= 50 && var.boot_volume_gb <= 200
    error_message = "boot_volume_gb must be between 50 and 200 (the Always Free total)."
  }
}

variable "k3s_version" {
  description = "Pinned k3s release."
  type        = string
  default     = "v1.37.2+k3s1"
}

variable "k3s_install_sha256" {
  description = "SHA-256 of k3s's install.sh at k3s_version. The script then verifies the k3s binary against the release's checksum file."
  type        = string
  default     = "ed01f89fd977bf20ac1516bbebf8370bf3ddbaa55dac8aba610956a4c78cc00b"
}

variable "budget_alert_email" {
  description = "Where the budget alert goes. Empty disables the budget resources."
  type        = string
  default     = ""
}

variable "budget_amount" {
  description = "Monthly budget in the account's currency; any spend at all triggers the alert."
  type        = number
  default     = 1
}
