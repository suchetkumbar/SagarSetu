# One VCN with one public subnet. The subnet's security list is the firewall:
# SSH only from admin_cidrs, HTTP/HTTPS from anywhere, nothing else inbound.
# The node's own iptables REJECT rules (Oracle's Ubuntu images ship them) are
# removed by cloud-init because they break pod networking; this list replaces them.

locals {
  vcn_cidr    = "10.0.0.0/16" # clear of k3s's 10.42/16 pods and 10.43/16 services
  subnet_cidr = "10.0.1.0/24"
  tags        = { "project" = "sagarsetu", "managed-by" = "opentofu" }
}

resource "oci_core_vcn" "main" {
  compartment_id = var.compartment_ocid
  display_name   = "sagarsetu-vcn"
  cidr_blocks    = [local.vcn_cidr]
  dns_label      = "sagarsetu"
  freeform_tags  = local.tags
}

resource "oci_core_internet_gateway" "main" {
  compartment_id = var.compartment_ocid
  vcn_id         = oci_core_vcn.main.id
  display_name   = "sagarsetu-igw"
  enabled        = true
  freeform_tags  = local.tags
}

resource "oci_core_route_table" "public" {
  compartment_id = var.compartment_ocid
  vcn_id         = oci_core_vcn.main.id
  display_name   = "sagarsetu-public"
  freeform_tags  = local.tags

  route_rules {
    destination       = "0.0.0.0/0"
    destination_type  = "CIDR_BLOCK"
    network_entity_id = oci_core_internet_gateway.main.id
  }
}

resource "oci_core_security_list" "node" {
  compartment_id = var.compartment_ocid
  vcn_id         = oci_core_vcn.main.id
  display_name   = "sagarsetu-node"
  freeform_tags  = local.tags

  egress_security_rules {
    destination = "0.0.0.0/0"
    protocol    = "all"
    stateless   = false
  }

  dynamic "ingress_security_rules" {
    for_each = var.admin_cidrs
    content {
      description = "SSH from admin"
      source      = ingress_security_rules.value
      protocol    = "6"
      tcp_options {
        min = 22
        max = 22
      }
    }
  }

  dynamic "ingress_security_rules" {
    for_each = [80, 443]
    content {
      description = "Gateway (Traefik): HTTP for ACME and redirect, HTTPS"
      source      = "0.0.0.0/0"
      protocol    = "6"
      tcp_options {
        min = ingress_security_rules.value
        max = ingress_security_rules.value
      }
    }
  }

  # Path MTU discovery ("fragmentation needed"), so large TLS records survive.
  ingress_security_rules {
    description = "ICMP fragmentation needed"
    source      = "0.0.0.0/0"
    protocol    = "1"
    icmp_options {
      type = 3
      code = 4
    }
  }

  # Node-local traffic inside the subnet (kubelet, flannel on one node).
  ingress_security_rules {
    description = "Intra-subnet"
    source      = local.subnet_cidr
    protocol    = "all"
  }
}

resource "oci_core_subnet" "public" {
  compartment_id             = var.compartment_ocid
  vcn_id                     = oci_core_vcn.main.id
  display_name               = "sagarsetu-public"
  cidr_block                 = local.subnet_cidr
  dns_label                  = "public"
  route_table_id             = oci_core_route_table.public.id
  security_list_ids          = [oci_core_security_list.node.id]
  prohibit_public_ip_on_vnic = false
  freeform_tags              = local.tags
}
