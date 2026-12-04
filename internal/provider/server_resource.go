package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/DanielChernov7/terraform-provider-nocthost/internal/client"
)

// pollInterval is how often the server is polled while waiting. The API
// docs ask for roughly every 5 seconds. Tests lower it.
var pollInterval = 5 * time.Second

// maxTransientFailures is how many failed GETs in a row (network, 5xx, 429)
// a wait tolerates before giving up. The client already retries each GET.
const maxTransientFailures = 5

const (
	defaultCreateTimeout = 30 * time.Minute
	defaultDeleteTimeout = 15 * time.Minute
)

var (
	_ resource.Resource                   = &serverResource{}
	_ resource.ResourceWithConfigure      = &serverResource{}
	_ resource.ResourceWithImportState    = &serverResource{}
	_ resource.ResourceWithValidateConfig = &serverResource{}
)

// NewServerResource returns the nocthost_server resource.
func NewServerResource() resource.Resource {
	return &serverResource{}
}

type serverResource struct {
	client *client.Client
}

type serverModel struct {
	ID               types.String   `tfsdk:"id"`
	Label            types.String   `tfsdk:"label"`
	PlanID           types.String   `tfsdk:"plan_id"`
	RegionID         types.String   `tfsdk:"region_id"`
	ProviderID       types.String   `tfsdk:"provider_id"`
	OSID             types.Int64    `tfsdk:"os_id"`
	AppSlug          types.String   `tfsdk:"app_slug"`
	App              types.String   `tfsdk:"app"`
	Password         types.String   `tfsdk:"password"`
	SSHKey           types.String   `tfsdk:"ssh_key"`
	SSHPasswordLogin types.Bool     `tfsdk:"ssh_password_login"`
	PublicIPv4       types.Bool     `tfsdk:"public_ipv4"`
	Tags             types.Set      `tfsdk:"tags"`
	Metadata         types.Map      `tfsdk:"metadata"`
	TrafficCapGB     types.Int64    `tfsdk:"traffic_cap_gb"`
	TrafficCapAction types.String   `tfsdk:"traffic_cap_action"`
	Status           types.String   `tfsdk:"status"`
	IPv4             types.String   `tfsdk:"ipv4"`
	IPv6             types.String   `tfsdk:"ipv6"`
	NAT              types.Object   `tfsdk:"nat"`
	HourlyPrice      types.Float64  `tfsdk:"hourly_price"`
	Image            types.String   `tfsdk:"image"`
	AccessType       types.String   `tfsdk:"access_type"`
	CreatedAt        types.String   `tfsdk:"created_at"`
	Timeouts         timeouts.Value `tfsdk:"timeouts"`
}

var natAttrTypes = map[string]attr.Type{
	"ipv4":       types.StringType,
	"ssh_port":   types.Int64Type,
	"port_start": types.Int64Type,
	"port_count": types.Int64Type,
}

var tagRE = regexp.MustCompile(`^[a-z0-9._:-]+$`)

func (r *serverResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_server"
}

func (r *serverResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	createInput := []planmodifier.String{createInputReplace{}}

	resp.Schema = schema.Schema{
		MarkdownDescription: "A NoctHost cloud server, billed by the hour from the prepaid balance. " +
			"Creating it deploys a real server (`POST /servers`) and waits until it is `ACTIVE`; destroying it deletes the server " +
			"(billing stops the same hour) and waits until it is gone. `label`, `tags`, `metadata`, `traffic_cap_gb`, " +
			"`traffic_cap_action` and `public_ipv4` change in place; changing anything else replaces the server.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Server ID.",
				Computed:            true,
				PlanModifiers:       keep,
			},
			"label": schema.StringAttribute{
				MarkdownDescription: "Server name, also used as the hostname. Latin letters, digits, dot, dash and underscore, up to 64 characters. Can be changed in place.",
				Required:            true,
				Validators: []validator.String{
					stringvalidator.LengthBetween(1, 64),
					stringvalidator.RegexMatches(regexp.MustCompile(`^[a-zA-Z0-9._-]+$`), "must contain only Latin letters, digits, dot, dash and underscore"),
				},
			},
			"plan_id": schema.StringAttribute{
				MarkdownDescription: "Size to deploy. The standard sizes work on every cloud: `vc2-1c-1gb` (Micro), `vc2-1c-2gb` (Starter), `vc2-2c-4gb` (Standard), `vc2-4c-8gb` (Pro), `vc2-6c-16gb` (Beast), `vc2-8c-32gb` (Titan), `vc2-16c-64gb` (Colossus), `vc2-24c-96gb` (Leviathan). GPU sizes come from the `nocthost_gpu_plans` data source; all sizes and prices are on https://nocthost.com/pricing.",
				Required:            true,
				PlanModifiers:       replace,
			},
			"region_id": schema.StringAttribute{
				MarkdownDescription: "Region (city) code, for example `ams`. See the `nocthost_regions` data source.",
				Required:            true,
				PlanModifiers:       replace,
			},
			"provider_id": schema.StringAttribute{
				MarkdownDescription: "Cloud backend: `vultr`, `digitalocean`, `hetzner`, `linode`, `nocthost` (NoctHost Cloud) and others listed by the `nocthost_providers` data source. If omitted, the API uses its default backend (`vultr`); set it explicitly for predictable plans.",
				Optional:            true,
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace(), stringplanmodifier.UseStateForUnknown()},
			},
			"os_id": schema.Int64Attribute{
				MarkdownDescription: "Operating system ID from the catalog. If omitted, the API picks the default image: Ubuntu 22.04 (`1743`) on cloud servers. " +
					"Conflicts with `app_slug` and `app`. Changing it replaces the server (see the import note below).",
				Optional:      true,
				PlanModifiers: []planmodifier.Int64{createInputReplace{}},
				Validators: []validator.Int64{
					int64validator.AtLeast(1),
					int64validator.ConflictsWith(path.MatchRoot("app_slug"), path.MatchRoot("app")),
				},
			},
			"app_slug": schema.StringAttribute{
				MarkdownDescription: "Legacy one-click app to install instead of a plain OS (Vultr only). Conflicts with `os_id` and `app`.",
				Optional:            true,
				PlanModifiers:       createInput,
				Validators: []validator.String{
					stringvalidator.ConflictsWith(path.MatchRoot("app")),
				},
			},
			"app": schema.StringAttribute{
				MarkdownDescription: "Ready-made app from the NoctHost catalog, installed on its base OS at first boot (for example `docker`). " +
					"Conflicts with `os_id` and `app_slug`. Changing it replaces the server.",
				Optional:      true,
				PlanModifiers: createInput,
				Validators: []validator.String{
					stringvalidator.LengthBetween(1, 64),
				},
			},
			"password": schema.StringAttribute{
				MarkdownDescription: "Root password: 12 to 72 Latin characters with at least three of lowercase, uppercase, digits and symbols, no spaces. " +
					"Required by the API for almost every image. It is stored in Terraform state, so protect your state. Changing it replaces the server.",
				Optional:      true,
				Sensitive:     true,
				PlanModifiers: createInput,
				Validators: []validator.String{
					stringvalidator.LengthBetween(12, 72),
					stringvalidator.RegexMatches(regexp.MustCompile(`^[\x21-\x7E]+$`), "must contain only printable Latin characters without spaces"),
				},
			},
			"ssh_key": schema.StringAttribute{
				MarkdownDescription: "Public SSH key installed for root at first boot (the whole line, starting with `ssh-ed25519`, `ssh-rsa` or `ecdsa-sha2-nistp256`). Changing it replaces the server.",
				Optional:            true,
				PlanModifiers:       createInput,
			},
			"ssh_password_login": schema.BoolAttribute{
				MarkdownDescription: "Set to `false` to turn off SSH password login for root, so only `ssh_key` works (the password still works in the web console). " +
					"Needs `ssh_key`. Applied at first boot; changing it replaces the server. Ignored on Windows.",
				Optional:      true,
				PlanModifiers: []planmodifier.Bool{createInputReplace{}},
			},
			"public_ipv4": schema.BoolAttribute{
				MarkdownDescription: "NoctHost Cloud only (`provider_id = \"nocthost\"`): give the server its own public IPv4 (`true`) or run it on IPv6 with " +
					"incoming IPv4 through forwarded ports (`false`, see `nat`). Changes in place; the hourly price changes with it. " +
					"If omitted, the API default applies and the current setting is kept.",
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
			"tags": schema.SetAttribute{
				MarkdownDescription: "Labels for your own bookkeeping, for example `customer:42`. Up to 10, each lowercase `a-z 0-9 . _ : -` and up to 64 characters. " +
					"Changes in place; removing the attribute clears them.",
				Optional:    true,
				ElementType: types.StringType,
				Validators: []validator.Set{
					setvalidator.SizeAtMost(10),
					setvalidator.ValueStringsAre(
						stringvalidator.LengthBetween(1, 64),
						stringvalidator.RegexMatches(tagRE, "must be lowercase Latin letters, digits, dot, underscore, colon or dash"),
					),
				},
			},
			"metadata": schema.MapAttribute{
				MarkdownDescription: "Flat map of strings stored with the server (up to 32 keys, 4 KB in total). Changes in place; removing the attribute clears it.",
				Optional:            true,
				ElementType:         types.StringType,
				Validators: []validator.Map{
					mapvalidator.SizeAtMost(32),
				},
			},
			"traffic_cap_gb": schema.Int64Attribute{
				MarkdownDescription: "Monthly outbound traffic limit in GB (whole number from 1). Changes in place; removing it removes the limit.",
				Optional:            true,
				Validators: []validator.Int64{
					int64validator.AtLeast(1),
				},
			},
			"traffic_cap_action": schema.StringAttribute{
				MarkdownDescription: "What happens when `traffic_cap_gb` is reached: `throttle` or `stop`. If omitted, the API picks the default for the cloud. " +
					"Only used together with `traffic_cap_gb`. Changes in place.",
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.String{trafficCapActionModifier{}},
				Validators: []validator.String{
					stringvalidator.OneOf("throttle", "stop"),
					stringvalidator.AlsoRequires(path.MatchRoot("traffic_cap_gb")),
				},
			},
			"status": schema.StringAttribute{
				MarkdownDescription: "Server status: `PROVISIONING`, `ACTIVE`, `STOPPED`, `SUSPENDED`, `ARCHIVED`, `DESTROYING`, `DESTROYED` or `ERROR`.",
				Computed:            true,
			},
			"ipv4": schema.StringAttribute{
				MarkdownDescription: "Public IPv4 address. Null on a NoctHost Cloud server without `public_ipv4`; connect through `nat` then.",
				Computed:            true,
			},
			"ipv6": schema.StringAttribute{
				MarkdownDescription: "IPv6 address (NoctHost Cloud).",
				Computed:            true,
			},
			"nat": schema.SingleNestedAttribute{
				MarkdownDescription: "NoctHost Cloud server without its own IPv4: how to reach it. SSH is `ssh -p <ssh_port> root@<ipv4>`, " +
					"and ports `port_start` to `port_start + port_count - 1` on that address are forwarded to the server. Null otherwise.",
				Computed: true,
				Attributes: map[string]schema.Attribute{
					"ipv4":       schema.StringAttribute{Computed: true, MarkdownDescription: "Shared IPv4 address of the node."},
					"ssh_port":   schema.Int64Attribute{Computed: true, MarkdownDescription: "Port forwarded to SSH (22) on the server."},
					"port_start": schema.Int64Attribute{Computed: true, MarkdownDescription: "First forwarded port."},
					"port_count": schema.Int64Attribute{Computed: true, MarkdownDescription: "Number of forwarded ports."},
				},
			},
			"hourly_price": schema.Float64Attribute{
				MarkdownDescription: "Price per hour in USD.",
				Computed:            true,
			},
			"image": schema.StringAttribute{
				MarkdownDescription: "Installed OS or app, as a readable name.",
				Computed:            true,
				PlanModifiers:       keep,
			},
			"access_type": schema.StringAttribute{
				MarkdownDescription: "How to log in: `ssh` or `rdp` (Windows).",
				Computed:            true,
				PlanModifiers:       keep,
			},
			"created_at": schema.StringAttribute{
				MarkdownDescription: "Creation time (RFC 3339).",
				Computed:            true,
				PlanModifiers:       keep,
			},
		},
		Blocks: map[string]schema.Block{
			"timeouts": timeouts.Block(ctx, timeouts.Opts{
				Create: true,
				Delete: true,
			}),
		},
	}
}

func (r *serverResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", fmt.Sprintf("expected *client.Client, got %T", req.ProviderData))
		return
	}
	r.client = c
}

func (r *serverResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg serverModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !cfg.SSHPasswordLogin.IsUnknown() && !cfg.SSHPasswordLogin.IsNull() && !cfg.SSHPasswordLogin.ValueBool() &&
		cfg.SSHKey.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("ssh_password_login"), "ssh_key required",
			"ssh_password_login = false turns off SSH password login, so set ssh_key or nobody can log in over SSH.")
	}
	if !cfg.PublicIPv4.IsUnknown() && !cfg.PublicIPv4.IsNull() && cfg.PublicIPv4.ValueBool() && !cfg.ProviderID.IsUnknown() &&
		cfg.ProviderID.ValueString() != client.ProviderNoctHost {
		resp.Diagnostics.AddAttributeError(path.Root("public_ipv4"), "public_ipv4 is for NoctHost Cloud only",
			"public_ipv4 can be set only with provider_id = \"nocthost\". Servers on the other clouds always get a public IPv4.")
	}
}

func (r *serverResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan serverModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	createTimeout, diags := plan.Timeouts.Create(ctx, defaultCreateTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	in := client.CreateServerRequest{
		Label:      plan.Label.ValueString(),
		PlanID:     plan.PlanID.ValueString(),
		RegionID:   plan.RegionID.ValueString(),
		ProviderID: plan.ProviderID.ValueString(),
		AppSlug:    plan.AppSlug.ValueString(),
		App:        plan.App.ValueString(),
		Password:   plan.Password.ValueString(),
		SSHKey:     plan.SSHKey.ValueString(),
	}
	if known(plan.OSID) {
		v := plan.OSID.ValueInt64()
		in.OSID = &v
	}
	if known(plan.SSHPasswordLogin) {
		v := plan.SSHPasswordLogin.ValueBool()
		in.SSHPasswordLogin = &v
	}
	if known(plan.PublicIPv4) {
		v := plan.PublicIPv4.ValueBool()
		in.PublicIPv4 = &v
	}
	if known(plan.TrafficCapGB) {
		v := plan.TrafficCapGB.ValueInt64()
		in.TrafficCapGB = &v
		if known(plan.TrafficCapAction) {
			in.TrafficCapAction = plan.TrafficCapAction.ValueString()
		}
	}
	if known(plan.Tags) {
		resp.Diagnostics.Append(plan.Tags.ElementsAs(ctx, &in.Tags, false)...)
	}
	if known(plan.Metadata) {
		resp.Diagnostics.Append(plan.Metadata.ElementsAs(ctx, &in.Metadata, false)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}

	// One Idempotency-Key per create: every retry of the POST reuses it, so a
	// dropped connection or a 5xx never buys a second server.
	key := client.NewIdempotencyKey()
	srv, err := r.client.CreateServer(ctx, in, key)
	if err != nil {
		resp.Diagnostics.AddError("Error creating NoctHost server", err.Error())
		return
	}
	tflog.Info(ctx, "NoctHost server accepted, waiting until ACTIVE", map[string]any{"id": srv.ID})

	// Save the server right away, so a failure while waiting never loses it.
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateCreatedKey, privateCreatedValue)...)
	resp.Diagnostics.Append(applyServer(ctx, &plan, srv)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	waitCtx, cancel := context.WithTimeout(ctx, createTimeout)
	defer cancel()
	last, err := r.waitActive(waitCtx, srv.ID)
	if last != nil {
		resp.Diagnostics.Append(applyServer(ctx, &plan, last)...)
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
	if err == nil {
		return
	}
	var tErr *transientWaitError
	if errors.As(err, &tErr) {
		// The server exists and is recorded; only its status could not be
		// read. A warning keeps it in state untainted: the next plan or apply
		// refreshes it instead of destroying a server that may be fine.
		resp.Diagnostics.AddWarning("NoctHost server created, status not confirmed",
			err.Error()+". The server is saved in state with its last known status; run terraform refresh or plan to update it.")
		return
	}
	resp.Diagnostics.AddError("Error waiting for NoctHost server to become ACTIVE", err.Error())
}

// transientWaitError means polling gave up after repeated network or 5xx
// failures; the server itself may be fine.
type transientWaitError struct {
	id  string
	err error
}

func (e *transientWaitError) Error() string {
	return fmt.Sprintf("could not read server %s after %d attempts in a row: %v", e.id, maxTransientFailures+1, e.err)
}

func (e *transientWaitError) Unwrap() error { return e.err }

func (r *serverResource) waitActive(ctx context.Context, id string) (*client.Server, error) {
	var last *client.Server
	failures := 0
	for {
		srv, err := r.client.GetServer(ctx, id)
		if err != nil {
			if ctx.Err() != nil {
				return last, fmt.Errorf("server %s did not become ACTIVE before the create timeout (last status %s)", id, statusOf(last))
			}
			if !client.IsTransient(err) {
				return last, err
			}
			failures++
			if failures > maxTransientFailures {
				return last, &transientWaitError{id: id, err: err}
			}
			tflog.Warn(ctx, "NoctHost server status read failed, retrying", map[string]any{"id": id, "error": err.Error(), "failures": failures})
		} else {
			failures = 0
			last = srv
			if done, err := activeOrFailed(srv); done {
				return srv, err
			}
		}
		select {
		case <-ctx.Done():
			return last, fmt.Errorf("server %s did not become ACTIVE before the create timeout (last status %s)", id, statusOf(last))
		case <-time.After(pollInterval):
		}
	}
}

// activeOrFailed reports whether waiting is over, and with which error.
// Unknown statuses keep waiting.
func activeOrFailed(srv *client.Server) (bool, error) {
	switch srv.Status {
	case client.StatusActive:
		return true, nil
	case client.StatusError:
		reason := "unknown reason"
		if srv.FailureReason != nil && *srv.FailureReason != "" {
			reason = *srv.FailureReason
		}
		return true, fmt.Errorf("server %s failed to deploy: %s. It is marked tainted; the next apply destroys and recreates it", srv.ID, reason)
	case client.StatusSuspended:
		return true, fmt.Errorf("server %s is SUSPENDED: the prepaid balance ran out. Top up the balance; the server is marked tainted", srv.ID)
	case client.StatusStopped:
		return true, fmt.Errorf("server %s is STOPPED and will not start by itself. Start it in the dashboard; the server is marked tainted", srv.ID)
	case client.StatusDestroying, client.StatusDestroyed, client.StatusArchived:
		return true, fmt.Errorf("server %s reached status %s while deploying", srv.ID, srv.Status)
	default:
		return false, nil
	}
}

func statusOf(s *client.Server) string {
	if s == nil {
		return "unknown"
	}
	return s.Status
}

func (r *serverResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state serverModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	srv, err := r.client.GetServer(ctx, state.ID.ValueString())
	if client.IsNotFound(err) || (err == nil && (srv.Status == client.StatusDestroyed || srv.Status == client.StatusDestroying)) {
		tflog.Warn(ctx, "NoctHost server is gone, removing from state", map[string]any{"id": state.ID.ValueString()})
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		// Only a 404 removes the server from state. A 5xx or a network error
		// is reported and the state is left as it is.
		resp.Diagnostics.AddError("Error reading NoctHost server", err.Error())
		return
	}

	resp.Diagnostics.Append(applyServer(ctx, &state, srv)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *serverResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state serverModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	id := state.ID.ValueString()
	var u client.UpdateServerRequest
	if !plan.Label.Equal(state.Label) {
		v := plan.Label.ValueString()
		u.Label = &v
	}
	if !plan.Tags.Equal(state.Tags) && !plan.Tags.IsUnknown() {
		tags := []string{}
		if !plan.Tags.IsNull() {
			resp.Diagnostics.Append(plan.Tags.ElementsAs(ctx, &tags, false)...)
		}
		u.Tags = &tags
	}
	if !plan.Metadata.Equal(state.Metadata) && !plan.Metadata.IsUnknown() {
		if plan.Metadata.IsNull() {
			u.ClearMetadata = true
		} else {
			u.Metadata = map[string]string{}
			resp.Diagnostics.Append(plan.Metadata.ElementsAs(ctx, &u.Metadata, false)...)
		}
	}
	if resp.Diagnostics.HasError() {
		return
	}
	switch {
	case plan.TrafficCapGB.IsNull() && !state.TrafficCapGB.IsNull():
		u.ClearTrafficCap = true
	case known(plan.TrafficCapGB):
		actionChanged := known(plan.TrafficCapAction) && !plan.TrafficCapAction.Equal(state.TrafficCapAction)
		if !plan.TrafficCapGB.Equal(state.TrafficCapGB) || actionChanged {
			v := plan.TrafficCapGB.ValueInt64()
			u.TrafficCapGB = &v
			if known(plan.TrafficCapAction) {
				a := plan.TrafficCapAction.ValueString()
				u.TrafficCapAction = &a
			}
		}
	}

	var srv *client.Server
	var err error
	if !u.Empty() {
		srv, err = r.client.UpdateServer(ctx, id, u)
		if err != nil {
			resp.Diagnostics.AddError("Error updating NoctHost server", err.Error())
			return
		}
	}

	if known(plan.PublicIPv4) && !plan.PublicIPv4.Equal(state.PublicIPv4) {
		if err := r.setPublicIPv4(ctx, id, plan.PublicIPv4.ValueBool()); err != nil {
			resp.Diagnostics.AddError("Error changing public IPv4 of NoctHost server", err.Error())
			return
		}
		srv = nil
	}

	if srv == nil {
		srv, err = r.client.GetServer(ctx, id)
		if err != nil {
			resp.Diagnostics.AddError("Error reading NoctHost server after update", err.Error())
			return
		}
	}

	// Create-time inputs (password, ssh_key, os_id, app...) are only copied
	// from the plan to state here. After terraform import this records the
	// configured values without touching the server.
	plan.ID = state.ID
	resp.Diagnostics.Append(applyServer(ctx, &plan, srv)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// setPublicIPv4 switches a NoctHost Cloud server between its own IPv4 and NAT.
// A 409 from a repeated request is fine when the server is already where we want it.
func (r *serverResource) setPublicIPv4(ctx context.Context, id string, on bool) error {
	var err error
	if on {
		err = r.client.AttachPublicIPv4(ctx, id)
	} else {
		err = r.client.DetachPublicIPv4(ctx, id)
	}
	if err == nil || !client.IsConflict(err) {
		return err
	}
	srv, getErr := r.client.GetServer(ctx, id)
	if getErr != nil {
		return err
	}
	hasV4 := srv.IPv4 != nil && *srv.IPv4 != ""
	if hasV4 == on {
		return nil
	}
	return err
}

func (r *serverResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state serverModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	deleteTimeout, diags := state.Timeouts.Delete(ctx, defaultDeleteTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	id := state.ID.ValueString()
	err := r.client.DeleteServer(ctx, id)
	switch {
	case err == nil:
	case client.IsNotFound(err):
		return
	case client.IsConflict(err) && alreadyDestroying(err):
		// Someone (or a retried request) already started the deletion: wait for it.
	case client.IsConflict(err):
		// For example a dedicated server that is still being prepared: it
		// cannot be deleted until it is ready, and waiting here would only
		// burn the delete timeout.
		resp.Diagnostics.AddError("NoctHost server cannot be deleted right now",
			fmt.Sprintf("%s\n\nServer %s stays in state. Run terraform destroy again once it is ready (status ACTIVE).", err.Error(), id))
		return
	default:
		resp.Diagnostics.AddError("Error deleting NoctHost server", err.Error())
		return
	}

	waitCtx, cancel := context.WithTimeout(ctx, deleteTimeout)
	defer cancel()
	failures := 0
	lastStatus := "unknown"
	for {
		srv, err := r.client.GetServer(waitCtx, id)
		if client.IsNotFound(err) || (err == nil && srv.Status == client.StatusDestroyed) {
			return
		}
		if err != nil {
			if waitCtx.Err() != nil {
				resp.Diagnostics.AddError("Timeout waiting for NoctHost server deletion",
					fmt.Sprintf("server %s was not destroyed before the delete timeout (last status %s)", id, lastStatus))
				return
			}
			failures++
			if !client.IsTransient(err) || failures > maxTransientFailures {
				resp.Diagnostics.AddError("Error waiting for NoctHost server deletion", err.Error())
				return
			}
		} else {
			failures = 0
			lastStatus = srv.Status
		}
		select {
		case <-waitCtx.Done():
			resp.Diagnostics.AddError("Timeout waiting for NoctHost server deletion",
				fmt.Sprintf("server %s was not destroyed before the delete timeout (last status %s)", id, lastStatus))
			return
		case <-time.After(pollInterval):
		}
	}
}

func alreadyDestroying(err error) bool {
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return strings.Contains(strings.ToLower(apiErr.Message), "already being destroyed")
}

func (r *serverResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

type knowable interface {
	IsNull() bool
	IsUnknown() bool
}

func known(v knowable) bool { return !v.IsNull() && !v.IsUnknown() }

// applyServer copies API fields into the model. Inputs the API does not echo
// back (os_id, app_slug, app, password, ssh_key, ssh_password_login) are left
// as they are: null after import, the configured value otherwise.
func applyServer(ctx context.Context, m *serverModel, s *client.Server) (diags diag.Diagnostics) {
	m.ID = types.StringValue(s.ID)
	if s.Label != "" {
		m.Label = types.StringValue(s.Label)
	}
	if s.Plan != "" {
		m.PlanID = types.StringValue(s.Plan)
	}
	if s.Region != "" {
		m.RegionID = types.StringValue(s.Region)
	}
	if s.Provider != "" {
		m.ProviderID = types.StringValue(s.Provider)
	} else if m.ProviderID.IsUnknown() {
		m.ProviderID = types.StringNull()
	}
	m.Status = types.StringValue(s.Status)
	hasV4 := s.IPv4 != nil && *s.IPv4 != ""
	if hasV4 {
		m.IPv4 = types.StringValue(*s.IPv4)
	} else {
		m.IPv4 = types.StringNull()
	}
	if s.IPv6 != nil {
		m.IPv6 = stringOrNull(*s.IPv6)
	} else {
		m.IPv6 = types.StringNull()
	}
	if s.NAT != nil && s.NAT.Address() != "" {
		obj, d := types.ObjectValue(natAttrTypes, map[string]attr.Value{
			"ipv4":       types.StringValue(s.NAT.Address()),
			"ssh_port":   types.Int64Value(s.NAT.SSHPort),
			"port_start": types.Int64Value(s.NAT.PortStart),
			"port_count": types.Int64Value(s.NAT.PortCount),
		})
		diags = append(diags, d...)
		m.NAT = obj
	} else {
		m.NAT = types.ObjectNull(natAttrTypes)
	}
	if s.Provider == client.ProviderNoctHost {
		m.PublicIPv4 = types.BoolValue(hasV4)
	} else if m.PublicIPv4.IsUnknown() {
		m.PublicIPv4 = types.BoolNull()
	}
	if p, err := strconv.ParseFloat(s.HourlyPrice, 64); err == nil {
		m.HourlyPrice = types.Float64Value(p)
	} else {
		m.HourlyPrice = types.Float64Null()
	}
	m.Image = stringOrNull(s.Image)
	m.AccessType = stringOrNull(s.AccessType)
	m.CreatedAt = stringOrNull(s.CreatedAt)

	// Tags and metadata: an empty value from the API keeps whatever empty
	// form the state had (null or empty), so there is no diff between them.
	if len(s.Tags) == 0 {
		if !(known(m.Tags) && len(m.Tags.Elements()) == 0) {
			m.Tags = types.SetNull(types.StringType)
		}
	} else {
		tags := append([]string(nil), s.Tags...)
		sort.Strings(tags)
		v, d := types.SetValueFrom(ctx, types.StringType, tags)
		diags = append(diags, d...)
		m.Tags = v
	}
	if len(s.Metadata) == 0 {
		if !(known(m.Metadata) && len(m.Metadata.Elements()) == 0) {
			m.Metadata = types.MapNull(types.StringType)
		}
	} else {
		v, d := types.MapValueFrom(ctx, types.StringType, s.Metadata)
		diags = append(diags, d...)
		m.Metadata = v
	}
	if s.TrafficCap != nil {
		m.TrafficCapGB = types.Int64Value(s.TrafficCap.GB)
		m.TrafficCapAction = stringOrNull(s.TrafficCap.Action)
	} else {
		m.TrafficCapGB = types.Int64Null()
		m.TrafficCapAction = types.StringNull()
	}
	return diags
}

func stringOrNull(v string) types.String {
	if v == "" {
		return types.StringNull()
	}
	return types.StringValue(v)
}
