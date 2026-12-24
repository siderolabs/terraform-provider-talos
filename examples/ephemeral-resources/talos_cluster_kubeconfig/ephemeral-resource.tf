ephemeral "talos_machine_secrets" "this" {}

ephemeral "talos_cluster_kubeconfig" "this" {
  cluster_name    = "example-cluster"
  machine_secrets = ephemeral.talos_machine_secrets.this.machine_secrets
  endpoint        = "https://10.5.0.2:6443"
}

# Pin the validity window of the admin certificate: persist not_before in
# terraform_data. A new certificate is still generated on every open, so store
# kubeconfig_raw with a write-only argument (e.g. data_json_wo in Vault).
resource "terraform_data" "kubeconfig_nbf" {
  input = plantimestamp()
  lifecycle {
    ignore_changes = [input]
  }
}

ephemeral "talos_cluster_kubeconfig" "stable" {
  cluster_name    = "example-cluster"
  machine_secrets = ephemeral.talos_machine_secrets.this.machine_secrets
  endpoint        = "https://10.5.0.2:6443"
  not_before      = terraform_data.kubeconfig_nbf.output
  crt_ttl         = "87600h"
}
