# A NoctHost Cloud server on IPv6, reached over IPv4 through forwarded ports.
resource "nocthost_server" "cloud" {
  label              = "cloud-1"
  provider_id        = "nocthost"
  plan_id            = "nh-micro"
  region_id          = "ams"
  password           = var.root_password
  ssh_key            = file("~/.ssh/id_ed25519.pub")
  ssh_password_login = false # keys only

  public_ipv4 = false # set to true to get a public IPv4 (changes in place)

  tags     = ["customer:42", "env:prod"]
  metadata = { order = "A-1001" }

  traffic_cap_gb     = 500
  traffic_cap_action = "throttle"
}

output "cloud_ssh" {
  value = nocthost_server.cloud.nat == null ? "ssh root@${nocthost_server.cloud.ipv4}" : "ssh -p ${nocthost_server.cloud.nat.ssh_port} root@${nocthost_server.cloud.nat.ipv4}"
}
