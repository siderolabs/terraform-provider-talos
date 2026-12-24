resource "talos_machine_secrets" "machine_secrets" {}

# Experimental: generate a post-quantum (ML-DSA) Talos API certificate authority.
# Requires Talos v1.15 or newer. When post_quantum is unset, the Talos default is used.
resource "talos_machine_secrets" "post_quantum" {
  post_quantum = true
}
