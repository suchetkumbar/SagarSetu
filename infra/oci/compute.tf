data "oci_identity_availability_domains" "ads" {
  compartment_id = var.tenancy_ocid
}

# Latest Canonical Ubuntu 24.04 build for Ampere. Only read at creation: the
# instance ignores later image changes, so a new upstream build never
# triggers a replacement (and the loss of scarce Always Free capacity).
data "oci_core_images" "ubuntu" {
  compartment_id           = var.compartment_ocid
  operating_system         = "Canonical Ubuntu"
  operating_system_version = "24.04"
  shape                    = "VM.Standard.A1.Flex"
  sort_by                  = "TIMECREATED"
  sort_order               = "DESC"
}

locals {
  availability_domain = data.oci_identity_availability_domains.ads.availability_domains[var.availability_domain_index].name
  # k3s release tags contain "+", which must be escaped in the raw GitHub URL.
  k3s_version_url = replace(var.k3s_version, "+", "%2B")
}

resource "oci_core_instance" "node" {
  compartment_id      = var.compartment_ocid
  availability_domain = local.availability_domain
  display_name        = "sagarsetu-k3s"
  shape               = "VM.Standard.A1.Flex"
  freeform_tags       = local.tags

  shape_config {
    ocpus         = var.ocpus
    memory_in_gbs = var.memory_gb
  }

  source_details {
    source_type             = "image"
    source_id               = data.oci_core_images.ubuntu.images[0].id
    boot_volume_size_in_gbs = var.boot_volume_gb
  }

  create_vnic_details {
    subnet_id        = oci_core_subnet.public.id
    assign_public_ip = true
    hostname_label   = "k3s"
  }

  # Only the v2 metadata endpoint (token-protected), as for IMDSv2 on AWS.
  instance_options {
    are_legacy_imds_endpoints_disabled = true
  }

  metadata = {
    ssh_authorized_keys = trimspace(file(pathexpand(var.ssh_public_key_path)))
    user_data = base64encode(templatefile("${path.module}/cloud-init.yaml.tftpl", {
      k3s_version        = var.k3s_version
      k3s_version_url    = local.k3s_version_url
      k3s_install_sha256 = var.k3s_install_sha256
    }))
  }

  lifecycle {
    # cloud-init runs on first boot only; after that the node is configured by
    # GitOps (Argo CD), so changes here must not replace the instance.
    ignore_changes = [source_details[0].source_id, metadata]
  }
}
