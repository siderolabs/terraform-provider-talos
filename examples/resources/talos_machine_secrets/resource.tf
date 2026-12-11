resource "talos_machine_secrets" "machine_secrets" {}

# Optionally generate a post-quantum (ML-DSA) Talos API certificate authority.
# Requires Talos v1.15 or newer.
resource "talos_machine_secrets" "post_quantum" {
  post_quantum = true
}
