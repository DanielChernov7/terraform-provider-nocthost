package provider

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/DanielChernov7/terraform-provider-nocthost/internal/client"
)

const testSSHKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl test@example"

func importConfig(m *mockServer, password string) string {
	return providerBlock(m) + fmt.Sprintf(`
resource "nocthost_server" "test" {
  label     = "manual-1"
  plan_id   = "vc2-1c-1gb"
  region_id = "ams"
  os_id     = 1743
  password  = %q
  ssh_key   = %q
}
`, password, testSSHKey)
}

func checkID(want *string) resource.TestCheckFunc {
	return resource.TestCheckResourceAttrWith("nocthost_server.test", "id", func(v string) error {
		if v != *want {
			return fmt.Errorf("server id changed: %s -> %s (replaced)", *want, v)
		}
		return nil
	})
}

// 4.1: terraform import followed by apply must not destroy and recreate the
// server just because password, ssh_key and os_id are unknown after import.
func TestAccServer_importThenApplyKeepsServer(t *testing.T) {
	m := newMockServer(t)
	id := m.addOutOfBand("vultr", nil)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:             importConfig(m, testPassword),
				ResourceName:       "nocthost_server.test",
				ImportState:        true,
				ImportStateId:      id,
				ImportStatePersist: true,
			},
			{
				// First apply after import: in-place adoption, no create, no destroy.
				Config: importConfig(m, testPassword),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("nocthost_server.test", plancheck.ResourceActionUpdate),
					},
					PostApplyPostRefresh: []plancheck.PlanCheck{
						plancheck.ExpectEmptyPlan(),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					checkID(&id),
					resource.TestCheckResourceAttr("nocthost_server.test", "os_id", "1743"),
					resource.TestCheckResourceAttr("nocthost_server.test", "password", testPassword),
					resource.TestCheckResourceAttr("nocthost_server.test", "ssh_key", testSSHKey),
					func(_ *terraform.State) error {
						if n := m.createCount(); n != 0 {
							return fmt.Errorf("import + apply created %d servers", n)
						}
						if n := m.liveCount(); n != 1 {
							return fmt.Errorf("expected the imported server alive, %d alive", n)
						}
						if len(m.patches) != 0 {
							return fmt.Errorf("adoption must not call the API, got PATCH %v", m.patches)
						}
						return nil
					},
				),
			},
			{
				// And nothing left to do afterwards.
				Config:   importConfig(m, testPassword),
				PlanOnly: true,
			},
			{
				// A real change of a create-time input still replaces the server.
				Config: importConfig(m, "An0ther-Passw0rd!"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("nocthost_server.test", plancheck.ResourceActionDestroyBeforeCreate),
					},
				},
				Check: func(_ *terraform.State) error {
					if n := m.createCount(); n != 1 {
						return fmt.Errorf("expected 1 create after the password change, got %d", n)
					}
					return nil
				},
			},
		},
	})
}

// Plain import step with no config change afterwards: the plan right after
// import has only the in-place adoption of the create-time inputs, never a
// replacement.
func TestAccServer_importPlanIsNotReplace(t *testing.T) {
	m := newMockServer(t)
	id := m.addOutOfBand("vultr", []string{"env:prod"})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:             importConfig(m, testPassword),
				ResourceName:       "nocthost_server.test",
				ImportState:        true,
				ImportStateId:      id,
				ImportStatePersist: true,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("nocthost_server.test", "tags.#", "1"),
				),
			},
			{
				// The config has no tags, so the plan also clears them in place.
				Config: importConfig(m, testPassword),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("nocthost_server.test", plancheck.ResourceActionUpdate),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					checkID(&id),
					resource.TestCheckNoResourceAttr("nocthost_server.test", "tags"),
					func(_ *terraform.State) error {
						if m.createCount() != 0 || len(m.patches) != 1 {
							return fmt.Errorf("creates=%d patches=%v", m.createCount(), m.patches)
						}
						return nil
					},
				),
			},
		},
	})
}

// A server created by Terraform without ssh_key gets a new server when the
// key is added later: the key is installed only at first boot.
func TestAccServer_addingKeyToCreatedServerReplaces(t *testing.T) {
	m := newMockServer(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: providerBlock(m) + `
resource "nocthost_server" "test" {
  label     = "k-1"
  plan_id   = "vc2-1c-1gb"
  region_id = "ams"
  password  = "Str0ng-Passw0rd!"
}
`,
			},
			{
				Config: providerBlock(m) + fmt.Sprintf(`
resource "nocthost_server" "test" {
  label     = "k-1"
  plan_id   = "vc2-1c-1gb"
  region_id = "ams"
  password  = "Str0ng-Passw0rd!"
  ssh_key   = %q
}
`, testSSHKey),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("nocthost_server.test", plancheck.ResourceActionDestroyBeforeCreate),
					},
				},
			},
		},
	})
}

func cloudConfig(m *mockServer, extra string) string {
	return providerBlock(m) + fmt.Sprintf(`
resource "nocthost_server" "test" {
  label       = "cloud-1"
  provider_id = "nocthost"
  plan_id     = "nh-micro"
  region_id   = "ams"
  password    = "Str0ng-Passw0rd!"
  ssh_key     = %q
  ssh_password_login = false
%s
}
`, testSSHKey, extra)
}

func TestAccServer_cloudInPlaceChanges(t *testing.T) {
	m := newMockServer(t)
	var firstID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cloudConfig(m, `
  tags           = ["customer:42", "env:prod"]
  metadata       = { order = "A-1" }
  traffic_cap_gb = 500
`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("nocthost_server.test", "status", "ACTIVE"),
					resource.TestCheckNoResourceAttr("nocthost_server.test", "ipv4"),
					resource.TestCheckResourceAttr("nocthost_server.test", "public_ipv4", "false"),
					resource.TestCheckResourceAttrSet("nocthost_server.test", "ipv6"),
					resource.TestCheckResourceAttr("nocthost_server.test", "nat.ipv4", "198.51.100.1"),
					resource.TestCheckResourceAttr("nocthost_server.test", "nat.ssh_port", "20022"),
					resource.TestCheckResourceAttr("nocthost_server.test", "nat.port_count", "20"),
					resource.TestCheckResourceAttr("nocthost_server.test", "tags.#", "2"),
					resource.TestCheckResourceAttr("nocthost_server.test", "metadata.order", "A-1"),
					resource.TestCheckResourceAttr("nocthost_server.test", "traffic_cap_gb", "500"),
					resource.TestCheckResourceAttr("nocthost_server.test", "traffic_cap_action", "throttle"),
					resource.TestCheckResourceAttrWith("nocthost_server.test", "id", func(v string) error {
						firstID = v
						return nil
					}),
					func(_ *terraform.State) error {
						body := m.lastCreate()
						if body["sshPasswordLogin"] != false || body["trafficCapGb"] != float64(500) {
							return fmt.Errorf("create body: %v", body)
						}
						if _, ok := body["publicIpv4"]; ok {
							return fmt.Errorf("publicIpv4 must not be sent when unset: %v", body)
						}
						if m.unversioned != 0 {
							return fmt.Errorf("%d requests went without /v1", m.unversioned)
						}
						if !m.clientTags["terraform/test"] {
							return fmt.Errorf("X-NoctHost-Client not sent: %v", m.clientTags)
						}
						return nil
					},
				),
			},
			{
				Config: cloudConfig(m, `
  public_ipv4        = true
  tags               = ["customer:42"]
  traffic_cap_gb     = 800
  traffic_cap_action = "stop"
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("nocthost_server.test", plancheck.ResourceActionUpdate),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					checkID(&firstID),
					resource.TestCheckResourceAttr("nocthost_server.test", "public_ipv4", "true"),
					resource.TestCheckResourceAttr("nocthost_server.test", "ipv4", "198.51.100.7"),
					resource.TestCheckNoResourceAttr("nocthost_server.test", "nat"),
					resource.TestCheckResourceAttr("nocthost_server.test", "tags.#", "1"),
					resource.TestCheckNoResourceAttr("nocthost_server.test", "metadata"),
					resource.TestCheckResourceAttr("nocthost_server.test", "traffic_cap_gb", "800"),
					resource.TestCheckResourceAttr("nocthost_server.test", "traffic_cap_action", "stop"),
					func(_ *terraform.State) error {
						if m.ipv4Toggles != 1 || m.createCount() != 1 {
							return fmt.Errorf("toggles=%d creates=%d", m.ipv4Toggles, m.createCount())
						}
						return nil
					},
				),
			},
			{
				// Removing the limit and turning public IPv4 off, still in place.
				Config: cloudConfig(m, `
  public_ipv4 = false
  tags        = ["customer:42"]
`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("nocthost_server.test", plancheck.ResourceActionUpdate),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					checkID(&firstID),
					resource.TestCheckNoResourceAttr("nocthost_server.test", "ipv4"),
					resource.TestCheckResourceAttr("nocthost_server.test", "nat.ssh_port", "20022"),
					resource.TestCheckNoResourceAttr("nocthost_server.test", "traffic_cap_gb"),
					resource.TestCheckNoResourceAttr("nocthost_server.test", "traffic_cap_action"),
				),
			},
			{
				Config: cloudConfig(m, `
  public_ipv4 = false
  tags        = ["customer:42"]
`) + `
data "nocthost_servers" "tagged" {
  tag        = "customer:42"
  depends_on = [nocthost_server.test]
}
data "nocthost_servers" "none" {
  tag        = "customer:7"
  depends_on = [nocthost_server.test]
}
`,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("data.nocthost_servers.tagged", "servers.#", "1"),
					resource.TestCheckResourceAttr("data.nocthost_servers.tagged", "servers.0.tags.0", "customer:42"),
					resource.TestCheckResourceAttr("data.nocthost_servers.tagged", "servers.0.nat.ssh_port", "20022"),
					resource.TestCheckResourceAttrSet("data.nocthost_servers.tagged", "servers.0.ipv6"),
					resource.TestCheckResourceAttr("data.nocthost_servers.none", "servers.#", "0"),
				),
			},
		},
	})
}

func TestAccServer_configValidation(t *testing.T) {
	m := newMockServer(t)
	cases := map[string]struct {
		body string
		err  string
	}{
		"public ipv4 off cloud": {`label = "ok"
  plan_id = "vc2-1c-1gb"
  region_id = "ams"
  provider_id = "vultr"
  password = "Str0ng-Passw0rd!"
  public_ipv4 = true`, `NoctHost Cloud only`},
		"password login off without key": {`label = "ok"
  plan_id = "vc2-1c-1gb"
  region_id = "ams"
  password = "Str0ng-Passw0rd!"
  ssh_password_login = false`, `ssh_key required`},
		"bad tag": {`label = "ok"
  plan_id = "vc2-1c-1gb"
  region_id = "ams"
  password = "Str0ng-Passw0rd!"
  tags = ["Has Space"]`, `lowercase`},
		"action without limit": {`label = "ok"
  plan_id = "vc2-1c-1gb"
  region_id = "ams"
  password = "Str0ng-Passw0rd!"
  traffic_cap_action = "stop"`, `traffic_cap_gb`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testProviderFactories,
				Steps: []resource.TestStep{{
					Config:      providerBlock(m) + "resource \"nocthost_server\" \"test\" {\n  " + tc.body + "\n}\n",
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(tc.err),
				}},
			})
		})
	}
}

// 4.3: the create response is lost, the POST is retried with the same
// Idempotency-Key and the API replays the first server: one server bought.
func TestAccServer_idempotentCreateRetry(t *testing.T) {
	m := newMockServer(t)
	m.loseCreateResponses = 1
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{{
			Config: serverConfig(m, "idem-1", "vc2-1c-1gb"),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("nocthost_server.test", "status", "ACTIVE"),
				func(_ *terraform.State) error {
					m.mu.Lock()
					defer m.mu.Unlock()
					if len(m.servers) != 1 {
						return fmt.Errorf("expected one server bought, got %d", len(m.servers))
					}
					if len(m.createKeys) != 2 || m.createKeys[0] == "" || m.createKeys[0] != m.createKeys[1] {
						return fmt.Errorf("create attempts must share one Idempotency-Key: %q", m.createKeys)
					}
					return nil
				},
			),
		}},
	})
}

// 4.10: a few failed GETs while waiting do not break the create.
func TestAccServer_waitToleratesTransientErrors(t *testing.T) {
	m := newMockServer(t)
	m.failGets = 8 // more than one client call retries on its own
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{{
			Config: serverConfig(m, "flaky-1", "vc2-1c-1gb"),
			Check:  resource.TestCheckResourceAttr("nocthost_server.test", "status", "ACTIVE"),
		}},
	})
}

// 4.10: when the status cannot be read at all after the create, the server is
// kept in state, not tainted, so the next apply does not replace it.
func TestAccServer_waitGivesUpWithoutTaint(t *testing.T) {
	m := newMockServer(t)
	// (1 + MaxRetries) attempts per GET, maxTransientFailures+1 polls.
	m.failGets = 6 * (maxTransientFailures + 1)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: serverConfig(m, "blind-1", "vc2-1c-1gb"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet("nocthost_server.test", "id"),
					func(s *terraform.State) error {
						rs := s.RootModule().Resources["nocthost_server.test"]
						if rs == nil || rs.Primary.Tainted {
							return fmt.Errorf("server must stay in state untainted: %+v", rs)
						}
						return nil
					},
				),
			},
			{
				Config: serverConfig(m, "blind-1", "vc2-1c-1gb"),
				Check: func(_ *terraform.State) error {
					if n := m.createCount(); n != 1 {
						return fmt.Errorf("server was replaced: %d creates", n)
					}
					return nil
				},
			},
		},
	})
}

// Read: a 5xx is an error, never a reason to forget the server.
func TestAccServer_readErrorKeepsState(t *testing.T) {
	m := newMockServer(t)
	var firstID string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: serverConfig(m, "r-1", "vc2-1c-1gb"),
				Check: resource.TestCheckResourceAttrWith("nocthost_server.test", "id", func(v string) error {
					firstID = v
					return nil
				}),
			},
			{
				PreConfig:   func() { m.mu.Lock(); m.failGets = 1000; m.mu.Unlock() },
				Config:      serverConfig(m, "r-1", "vc2-1c-1gb"),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`Error reading NoctHost server`),
			},
			{
				PreConfig: func() { m.mu.Lock(); m.failGets = 0; m.mu.Unlock() },
				Config:    serverConfig(m, "r-1", "vc2-1c-1gb"),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkID(&firstID),
					func(_ *terraform.State) error {
						if n := m.createCount(); n != 1 {
							return fmt.Errorf("server recreated after a read error: %d creates", n)
						}
						return nil
					},
				),
			},
		},
	})
}

// A dedicated server still being prepared cannot be deleted: fail at once
// with the API's message instead of waiting out the delete timeout.
func TestAccServer_deleteConflictFailsFast(t *testing.T) {
	m := newMockServer(t)
	const msg = "This dedicated server is still being prepared. You can delete it as soon as it is ready."
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: serverConfig(m, "ded-1", "vc2-1c-1gb"),
			},
			{
				PreConfig:   func() { m.mu.Lock(); m.deleteConflict = msg; m.mu.Unlock() },
				Config:      providerBlock(m),
				ExpectError: regexp.MustCompile(`still being prepared`),
			},
			{
				PreConfig: func() { m.mu.Lock(); m.deleteConflict = ""; m.mu.Unlock() },
				Config:    providerBlock(m),
				Check: func(_ *terraform.State) error {
					if n := m.liveCount(); n != 0 {
						return fmt.Errorf("%d servers alive", n)
					}
					return nil
				},
			},
		},
	})
}

func TestAlreadyDestroying(t *testing.T) {
	if !alreadyDestroying(&client.APIError{StatusCode: 409, Message: "Already being destroyed"}) {
		t.Fatal("expected true")
	}
	if alreadyDestroying(&client.APIError{StatusCode: 409, Message: "This dedicated server is still being prepared."}) {
		t.Fatal("expected false")
	}
}
