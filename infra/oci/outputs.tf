output "public_ip" {
  description = "The node's public IPv4 address (ephemeral: kept while the instance exists)."
  value       = oci_core_instance.node.public_ip
}

output "base_domain" {
  description = "Free wildcard DNS name for the node (sslip.io), used for the gateway's hostnames."
  value       = "${replace(oci_core_instance.node.public_ip, ".", "-")}.sslip.io"
}

output "ssh" {
  description = "SSH command (key-only; the user is ubuntu)."
  value       = "ssh ubuntu@${oci_core_instance.node.public_ip}"
}

output "kube_api_tunnel" {
  description = "The Kubernetes API is not exposed; reach it through an SSH tunnel."
  value       = "ssh -N -L 6443:127.0.0.1:6443 ubuntu@${oci_core_instance.node.public_ip}"
}

output "availability_domain" {
  value = local.availability_domain
}
