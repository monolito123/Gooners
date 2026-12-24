package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/monolito123/Gooners/payments/platform/internal/api"
	"github.com/monolito123/Gooners/payments/platform/internal/config"
	"github.com/monolito123/Gooners/payments/platform/internal/ledger"
	"github.com/monolito123/Gooners/payments/platform/internal/payments"
	"github.com/monolito123/Gooners/payments/platform/internal/receipts"
	"github.com/monolito123/Gooners/payments/platform/internal/vault"
	"github.com/monolito123/Gooners/payments/platform/pkg/nostr"
)

// opsCommands are the operator commands (see the package comment and the runbook).
var opsCommands = map[string]func(context.Context, []string) error{
	"merchant-status":      merchantStatus,
	"merchant-risk":        merchantRisk,
	"merchant-tier":        merchantTier,
	"downgrades":           downgrades,
	"downgrade-clear":      downgradeClear,
	"root-rebinds":         rootRebinds,
	"root-rebind":          rootRebind,
	"root-rebind-decide":   rootRebindDecide,
	"root-rebind-code":     rootRebindCode,
	"app-versions":         appVersions,
	"app-block":            appBlock,
	"app-unblock":          appUnblock,
	"terminal-revoke":      terminalRevoke,
	"device-revoke":        deviceRevoke,
	"payout-schedules":     payoutSchedules,
	"payout-schedule-stop": payoutScheduleStop,
	"public-name":          publicName,
	"public-name-withdraw": publicNameWithdraw,
	"apikey-list":          apikeyList,
	"apikey-revoke":        apikeyRevoke,
	"oauth-client":         oauthClient,
	"oauth-client-list":    oauthClientList,
	"oauth-client-revoke":  oauthClientRevoke,
	"signing-key":          signingKey,
	"signing-key-list":     signingKeyList,
	"signing-key-revoke":   signingKeyRevoke,
	"disputes-import":      disputesImport,
	"disputes-list":        disputesList,
	"dispute-show":         disputeShow,
	"dispute-filed":        disputeFiled,
	"write-off":            writeOff,
	"recon-card":           reconCard,
	"recon-pix":            reconPix,
	"recon-exceptions":     reconExceptions,
	"recon-resolve":        reconResolve,
	"recon-allocate":       reconAllocate,
	"recon-custody":        reconCustody,
	"nostr-republish":      nostrRepublish,
	"outcomes":             outcomes,
	"outcome-decide":       outcomeDecide,
	"deposit-decide":       depositDecide,
	"credit-decide":        creditDecide,
	"pix-decide":           pixDecide,
	"decripto":             deCripto,
	"decripto-filed":       deCriptoFiled,
	"compliance-cases":     complianceCases,
	"partner-keys":         partnerKeys,
	"partner-key-create":   partnerKeyCreate,
	"partner-key-destroy":  partnerKeyDestroy,
	"partner-key-decide":   partnerKeyDecide,
	"partner-key-restore":  partnerKeyRestore,
	"audit-verify":         auditVerify,
	"audit-accept":         auditAccept,
	"compliance-decide":    complianceDecide,
	"kyb":                  kybShow,
	"kyb-recheck":          kybRecheck,
	"login":                login,
	"whoami":               whoami,
}

type opsFlags struct {
	*flag.FlagSet
	tenant, reason, actor *string
}

// newOps parses a command about one tenant.
func newOps(name string, args []string, define func(fs *flag.FlagSet)) (*opsFlags, error) {
	var tenant string
	o, err := newPlatformOps(name, args, func(fs *flag.FlagSet) {
		fs.StringVar(&tenant, "tenant", "", "tenant UUID")
		if define != nil {
			define(fs)
		}
	})
	if err != nil {
		return nil, err
	}
	if tenant == "" {
		return nil, errors.New("-tenant is required")
	}
	o.tenant = &tenant
	return o, nil
}

// newPlatformOps parses a command about the whole platform.
func newPlatformOps(name string, args []string, define func(fs *flag.FlagSet)) (*opsFlags, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	o := &opsFlags{FlagSet: fs, reason: fs.String("reason", "", "why (kept in the audit trail)"),
		actor: fs.String("actor", "", "operator identity: with operator SSO it must be the e-mail you logged in as (platform login); kept in the audit trail")}
	if define != nil {
		define(fs)
	}
	return o, fs.Parse(args)
}

// requireActor requires a reason and resolves who runs the command: the operator the
// identity provider vouches for (operator.go), or, outside production without SSO, -actor.
func (o *opsFlags) requireActor(ctx context.Context) error {
	if *o.reason == "" {
		return errors.New("-reason is required")
	}
	return o.resolveActor(ctx)
}

// resolveActor resolves who runs the command, for commands that need no reason.
func (o *opsFlags) resolveActor(ctx context.Context) error {
	who, err := operatorIdentity(ctx, *o.actor)
	if err != nil {
		return err
	}
	*o.actor = who
	return nil
}

// withService runs f with a service backed by the database only (no card host or PSP).
func withService(ctx context.Context, f func(*payments.Service) error) error {
	return withDB(ctx, func(pool *pgxpool.Pool) error {
		if err := requireMigrated(ctx, pool); err != nil {
			return err
		}
		adv, err := config.ReadAdvances() // the commands show and enforce the platform's own limits
		if err != nil {
			return err
		}
		return f(payments.New(payments.Config{Limits: adv.Limits, ReserveDays: adv.ReserveDays, Programmes: adv.Programmes}, payments.Deps{Pool: pool, Ledger: ledger.New(pool, log), Logger: log}))
	})
}

func requireMigrated(ctx context.Context, pool *pgxpool.Pool) error {
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil {
		return fmt.Errorf("the database is not migrated (run platform migrate): %w", err)
	}
	return nil
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func merchantStatus(ctx context.Context, args []string) error {
	var merchant, status string
	o, err := newOps("merchant-status", args, func(fs *flag.FlagSet) {
		fs.StringVar(&merchant, "merchant", "", "merchant ID")
		fs.StringVar(&status, "status", "", "active, restricted or closed")
	})
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		m, err := svc.SetMerchantStatus(ctx, *o.tenant, merchant, status, *o.reason, *o.actor)
		if err != nil {
			return err
		}
		return printJSON(m)
	})
}

// merchantRisk prints what is advanced to a merchant and why (docs/07 §1.4).
func merchantRisk(ctx context.Context, args []string) error {
	var merchant string
	o, err := newOps("merchant-risk", args, func(fs *flag.FlagSet) { fs.StringVar(&merchant, "merchant", "", "merchant ID") })
	if err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		r, err := svc.MerchantRisk(ctx, *o.tenant, merchant)
		if err != nil {
			return err
		}
		return printJSON(r)
	})
}

func merchantTier(ctx context.Context, args []string) error {
	var merchant, tier string
	o, err := newOps("merchant-tier", args, func(fs *flag.FlagSet) {
		fs.StringVar(&merchant, "merchant", "", "merchant ID")
		fs.StringVar(&tier, "tier", "", "the plan's risk tier: A, B, C or D")
	})
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		r, err := svc.SetMerchantTier(ctx, *o.tenant, merchant, tier, *o.reason, *o.actor)
		if err != nil {
			return err
		}
		return printJSON(r)
	})
}

// downgrades lists the reasons lowering merchants' risk tiers in a tenant.
func downgrades(ctx context.Context, args []string) error {
	o, err := newOps("downgrades", args, nil)
	if err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		l, err := svc.Downgrades(ctx, *o.tenant)
		if err != nil {
			return err
		}
		return printJSON(l)
	})
}

// downgradeClear closes one, once an operator has looked into it (runbook §4.14).
func downgradeClear(ctx context.Context, args []string) error {
	var merchant, cause string
	o, err := newOps("downgrade-clear", args, func(fs *flag.FlagSet) {
		fs.StringVar(&merchant, "merchant", "", "merchant ID")
		fs.StringVar(&cause, "cause", "", "dispute_ratio, fraud_spike, ticket_shift, journal_fork or kyb_change")
	})
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		r, err := svc.ClearDowngrade(ctx, *o.tenant, merchant, cause, *o.reason, *o.actor)
		if err != nil {
			return err
		}
		return printJSON(r)
	})
}

// rootRebinds lists the root key replacements waiting for someone, or one merchant's
// (runbook §4.15).
func rootRebinds(ctx context.Context, args []string) error {
	var merchant string
	o, err := newOps("root-rebinds", args, func(fs *flag.FlagSet) { fs.StringVar(&merchant, "merchant", "", "merchant ID (optional: its history)") })
	if err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		l, err := svc.RootRebinds(ctx, *o.tenant, merchant)
		if err != nil {
			return err
		}
		return printJSON(l)
	})
}

// rootRebind asks for a merchant's root key to be replaced; -reason says how the legal
// representative was identified again.
func rootRebind(ctx context.Context, args []string) error {
	var merchant, cause string
	o, err := newOps("root-rebind", args, func(fs *flag.FlagSet) {
		fs.StringVar(&merchant, "merchant", "", "merchant ID")
		fs.StringVar(&cause, "cause", "", "lost, or compromised (freezes the merchant's payouts now)")
	})
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		r, err := svc.RequestRootRebind(ctx, *o.tenant, merchant, cause, *o.reason, *o.actor)
		if err != nil {
			return err
		}
		return printJSON(r)
	})
}

func rootRebindDecide(ctx context.Context, args []string) error {
	var rebind, decision string
	o, err := newOps("root-rebind-decide", args, func(fs *flag.FlagSet) {
		fs.StringVar(&rebind, "rebind", "", "replacement ID (rkr_…)")
		fs.StringVar(&decision, "decision", "", "approve (another operator than the one who asked) or reject")
	})
	if err != nil {
		return err
	}
	if decision != "approve" && decision != "reject" {
		return errors.New("-decision is approve or reject")
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		r, err := svc.DecideRootRebind(ctx, *o.tenant, rebind, decision == "approve", *o.reason, *o.actor)
		if err != nil {
			return err
		}
		return printJSON(r)
	})
}

func rootRebindCode(ctx context.Context, args []string) error {
	var rebind string
	o, err := newOps("root-rebind-code", args, func(fs *flag.FlagSet) { fs.StringVar(&rebind, "rebind", "", "approved replacement ID (rkr_…)") })
	if err != nil {
		return err
	}
	if err := o.resolveActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		c, err := svc.RootRebindCode(ctx, *o.tenant, rebind, *o.actor)
		if err != nil {
			return err
		}
		return printJSON(c)
	})
}

// partnerKeys lists the partners' encryption keys, or one with what stands in the way of its
// destruction (runbook §4.23).
func partnerKeys(ctx context.Context, args []string) error {
	var tenant string
	if _, err := newPlatformOps("partner-keys", args, func(fs *flag.FlagSet) {
		fs.StringVar(&tenant, "tenant", "", "tenant UUID (optional: its key, and what stands in the way of its destruction)")
	}); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		l, err := svc.PartnerKeys(ctx, tenant)
		if err != nil {
			return err
		}
		return printJSON(l)
	})
}

// onPartnerKey runs a command about one partner's key. What it does in the KMS it does with the
// operator's own credentials: the platform's servers have no right to destroy a key.
func onPartnerKey(ctx context.Context, name string, args []string, define func(*flag.FlagSet), do func(*payments.Service, *opsFlags) (*payments.PartnerKey, error)) error {
	o, err := newOps(name, args, define)
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		k, err := do(svc, o)
		if err != nil {
			return err
		}
		return printJSON(k)
	})
}

func partnerKeyCreate(ctx context.Context, args []string) error {
	return onPartnerKey(ctx, "partner-key-create", args, nil, func(svc *payments.Service, o *opsFlags) (*payments.PartnerKey, error) {
		kms, err := vault.FromEnv(vault.ForVault)
		if err != nil {
			return nil, err
		}
		return svc.CreatePartnerKey(ctx, kms, *o.tenant, *o.reason, *o.actor)
	})
}

func partnerKeyDestroy(ctx context.Context, args []string) error {
	return onPartnerKey(ctx, "partner-key-destroy", args, nil, func(svc *payments.Service, o *opsFlags) (*payments.PartnerKey, error) {
		return svc.RequestKeyDestruction(ctx, *o.tenant, *o.reason, *o.actor)
	})
}

func partnerKeyDecide(ctx context.Context, args []string) error {
	var decision string
	return onPartnerKey(ctx, "partner-key-decide", args, func(fs *flag.FlagSet) {
		fs.StringVar(&decision, "decision", "", "approve (another operator than the one who asked: destroys the key) or reject")
	}, func(svc *payments.Service, o *opsFlags) (*payments.PartnerKey, error) {
		switch decision {
		case "reject":
			return svc.DecideKeyDestruction(ctx, nil, *o.tenant, false, *o.reason, *o.actor)
		case "approve":
			kms, err := vault.FromEnv(vault.ForVault)
			if err != nil {
				return nil, err
			}
			return svc.DecideKeyDestruction(ctx, kms, *o.tenant, true, *o.reason, *o.actor)
		}
		return nil, errors.New("-decision is approve or reject")
	})
}

func partnerKeyRestore(ctx context.Context, args []string) error {
	return onPartnerKey(ctx, "partner-key-restore", args, nil, func(svc *payments.Service, o *opsFlags) (*payments.PartnerKey, error) {
		kms, err := vault.FromEnv(vault.ForVault)
		if err != nil {
			return nil, err
		}
		return svc.RestorePartnerKey(ctx, kms, *o.tenant, *o.reason, *o.actor)
	})
}

// appVersions shows what the merchants' phones run and the versions stopped (runbook §4.16).
func appVersions(ctx context.Context, args []string) error {
	if _, err := newPlatformOps("app-versions", args, nil); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		in, err := svc.AppVersions(ctx)
		if err != nil {
			return err
		}
		blocks, err := svc.VersionBlocks(ctx)
		if err != nil {
			return err
		}
		return printJSON(map[string]any{"versions": in, "blocks": blocks})
	})
}

// appBlock is the kill switch: it stops versions of an app or card SDK (runbook §4.16).
func appBlock(ctx context.Context, args []string) error {
	var b payments.VersionBlock
	var dry bool
	o, err := newPlatformOps("app-block", args, func(fs *flag.FlagSet) {
		fs.StringVar(&b.Component, "component", "", "android, ios, or a card SDK's name")
		fs.StringVar(&b.From, "from", "", "first version to stop (empty: from the first one)")
		fs.StringVar(&b.To, "to", "", "last version to stop (empty: every later one too)")
		fs.StringVar(&b.Effect, "effect", "", "no_card (no card sales) or update (nothing until the app is updated)")
		fs.BoolVar(&dry, "dry-run", false, "only count the phones it would stop")
	})
	if err != nil {
		return err
	}
	if !dry {
		if err := o.requireActor(ctx); err != nil {
			return err
		}
	}
	b.Reason = *o.reason
	return withService(ctx, func(svc *payments.Service) error {
		r, err := svc.BlockVersion(ctx, b, dry, *o.actor)
		if err != nil {
			return err
		}
		return printJSON(r)
	})
}

// appUnblock lets the versions a block stopped go on.
func appUnblock(ctx context.Context, args []string) error {
	var id string
	o, err := newPlatformOps("app-unblock", args, func(fs *flag.FlagSet) { fs.StringVar(&id, "block", "", "block ID (vbl_…)") })
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		r, err := svc.LiftVersionBlock(ctx, id, *o.reason, *o.actor)
		if err != nil {
			return err
		}
		return printJSON(r)
	})
}

func terminalRevoke(ctx context.Context, args []string) error {
	var terminal string
	o, err := newOps("terminal-revoke", args, func(fs *flag.FlagSet) { fs.StringVar(&terminal, "terminal", "", "terminal ID") })
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		t, err := svc.RevokeTerminal(ctx, *o.tenant, terminal, payments.Stop{By: payments.StoppedByOperator, Reason: *o.reason, Actor: *o.actor})
		if err != nil {
			return err
		}
		return printJSON(t)
	})
}

// deviceRevoke stops a merchant's lost or stolen phone.
func deviceRevoke(ctx context.Context, args []string) error {
	var device string
	o, err := newOps("device-revoke", args, func(fs *flag.FlagSet) {
		fs.StringVar(&device, "device", "", "device ID (dev_…, from the merchant in the back-office)")
	})
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		d, err := svc.StopDevice(ctx, *o.tenant, "", device, payments.Stop{By: payments.StoppedByOperator, Reason: *o.reason, Actor: *o.actor})
		if err != nil {
			return err
		}
		return printJSON(d)
	})
}

// payoutSchedules lists a partner's standing payouts, who set each one up and where it sends: what
// to read when one of its keys has leaked.
func payoutSchedules(ctx context.Context, args []string) error {
	var merchant string
	o, err := newOps("payout-schedules", args, func(fs *flag.FlagSet) { fs.StringVar(&merchant, "merchant", "", "one merchant's, the ended ones too") })
	if err != nil {
		return err
	}
	status := "active"
	if merchant != "" {
		status = ""
	}
	return withService(ctx, func(svc *payments.Service) error {
		for after := ""; ; {
			l, more, err := svc.PayoutSchedules(ctx, *o.tenant, merchant, status, after, 100)
			if err != nil {
				return err
			}
			for _, p := range l {
				if err := printJSON(p); err != nil {
					return err
				}
				after = p.ID
			}
			if !more {
				return nil
			}
		}
	})
}

func payoutScheduleStop(ctx context.Context, args []string) error {
	var id string
	o, err := newOps("payout-schedule-stop", args, func(fs *flag.FlagSet) {
		fs.StringVar(&id, "id", "", "standing payout ID (psch_…, from payout-schedules)")
	})
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		p, err := svc.CancelPayoutSchedule(ctx, *o.tenant, id, *o.reason, *o.actor)
		if err != nil {
			return err
		}
		return printJSON(p)
	})
}

// publicName says whose a name in the address of a payment link is: a complaint gives nothing else.
func publicName(ctx context.Context, args []string) error {
	var name string
	if _, err := newPlatformOps("public-name", args, func(fs *flag.FlagSet) { fs.StringVar(&name, "name", "", "the name, as in …/l/NAME/…") }); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		n, err := svc.PublicNameOwner(ctx, name)
		if err != nil {
			return err
		}
		return printJSON(n)
	})
}

// publicNameWithdraw takes a name from a shop that passes for somebody else with it.
func publicNameWithdraw(ctx context.Context, args []string) error {
	var name string
	o, err := newPlatformOps("public-name-withdraw", args, func(fs *flag.FlagSet) { fs.StringVar(&name, "name", "", "the name, as in …/l/NAME/…") })
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		merchant, err := svc.WithdrawPublicName(ctx, name, *o.reason, *o.actor)
		if err != nil {
			return err
		}
		return printJSON(map[string]any{"name": name, "merchant_id": merchant, "withdrawn": true})
	})
}

func apikeyList(ctx context.Context, args []string) error {
	o, err := newOps("apikey-list", args, nil)
	if err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		keys, err := svc.ListAPIKeys(ctx, *o.tenant)
		if err != nil {
			return err
		}
		return printJSON(keys)
	})
}

func apikeyRevoke(ctx context.Context, args []string) error {
	var id string
	o, err := newOps("apikey-revoke", args, func(fs *flag.FlagSet) { fs.StringVar(&id, "id", "", "key ID (ak_…, from apikey-list)") })
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error { return svc.RevokeAPIKey(ctx, *o.tenant, id, *o.reason, *o.actor) })
}

// oauthClient registers a partner's OAuth client for POST /oauth2/token: the certificate files
// give the thumbprints its TLS connections must present (RFC 8705).
func oauthClient(ctx context.Context, args []string) error {
	var name, scopes, certs string
	o, err := newOps("oauth-client", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "name", "", "the partner's name for this client")
		fs.StringVar(&scopes, "scopes", "", "comma-separated scopes")
		fs.StringVar(&certs, "cert", "", "the client's certificate (PEM), comma-separated for several")
	})
	if err != nil {
		return err
	}
	if err := o.resolveActor(ctx); err != nil {
		return err
	}
	var thumbprints []string
	for _, f := range strings.Split(certs, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		b, err := os.ReadFile(f) // #nosec G304 -- operator command, file named on its command line
		if err != nil {
			return err
		}
		blk, _ := pem.Decode(b)
		if blk == nil || blk.Type != "CERTIFICATE" {
			return fmt.Errorf("%s: no PEM certificate", f)
		}
		if _, err := x509.ParseCertificate(blk.Bytes); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		thumbprints = append(thumbprints, api.Thumbprint(blk.Bytes))
	}
	return withService(ctx, func(svc *payments.Service) error {
		c, err := svc.RegisterOAuthClient(ctx, *o.tenant, name, strings.Split(scopes, ","), thumbprints, *o.actor)
		if err != nil {
			return err
		}
		return printJSON(c)
	})
}

func oauthClientList(ctx context.Context, args []string) error {
	o, err := newOps("oauth-client-list", args, nil)
	if err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		cs, err := svc.ListOAuthClients(ctx, *o.tenant)
		if err != nil {
			return err
		}
		return printJSON(cs)
	})
}

func oauthClientRevoke(ctx context.Context, args []string) error {
	var id string
	o, err := newOps("oauth-client-revoke", args, func(fs *flag.FlagSet) { fs.StringVar(&id, "id", "", "client ID (cli_…)") })
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		return svc.RevokeOAuthClient(ctx, *o.tenant, id, *o.reason, *o.actor)
	})
}

// signingKey registers the public key a partner signs with whatever sends money out (docs/02 §1.7).
// Without -reason it only shows the key's ID, for the partner to confirm.
func signingKey(ctx context.Context, args []string) error {
	var name, file string
	o, err := newOps("signing-key", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "name", "", "what the partner signs with it")
		fs.StringVar(&file, "key", "", "file with the partner's public key (PEM: Ed25519 or ECDSA P-256), or - for standard input")
	})
	if err != nil {
		return err
	}
	var b []byte
	if file == "-" { // a container's user may not open /dev/stdin
		b, err = io.ReadAll(os.Stdin)
	} else {
		b, err = os.ReadFile(file) // #nosec G304 -- operator command, file named on its command line
	}
	if err != nil {
		return err
	}
	if *o.reason == "" {
		k, err := payments.ReadSigningKey(string(b))
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Nothing was registered. The key's ID is %s: have the partner read theirs to you, over a number you already had, and say in -reason how they did.\n", k.ID)
		return nil
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		k, err := svc.RegisterSigningKey(ctx, *o.tenant, name, string(b), *o.reason, *o.actor)
		if err != nil {
			return err
		}
		return printJSON(k)
	})
}

func signingKeyList(ctx context.Context, args []string) error {
	o, err := newOps("signing-key-list", args, nil)
	if err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		ks, err := svc.ListSigningKeys(ctx, *o.tenant)
		if err != nil {
			return err
		}
		return printJSON(ks)
	})
}

func signingKeyRevoke(ctx context.Context, args []string) error {
	var id string
	o, err := newOps("signing-key-revoke", args, func(fs *flag.FlagSet) { fs.StringVar(&id, "id", "", "key ID (sig_…, from signing-key-list)") })
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		return svc.RevokeSigningKey(ctx, *o.tenant, id, *o.reason, *o.actor)
	})
}

func disputesImport(ctx context.Context, args []string) error {
	var file string
	o, err := newOps("disputes-import", args, func(fs *flag.FlagSet) { fs.StringVar(&file, "file", "", "chargeback notice CSV") })
	if err != nil {
		return err
	}
	f, err := os.Open(file) // #nosec G304 -- operator command, file named on its command line
	if err != nil {
		return err
	}
	defer f.Close()
	notices, err := payments.ParseDisputeCSV(f, filepath.Base(file))
	if err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		failed := 0
		for _, n := range notices {
			d, err := svc.ApplyDisputeNotice(ctx, *o.tenant, n)
			if err != nil {
				failed++
				log.Error("dispute notice", "source", n.Source, "case", n.NetworkCaseID, "event", n.Event, "err", err)
				continue
			}
			log.Info("dispute notice", "source", n.Source, "dispute", d.ID, "status", d.Status)
		}
		if failed > 0 {
			return fmt.Errorf("%d of %d notices failed; fix them and import the file again (applied notices are skipped)", failed, len(notices))
		}
		return nil
	})
}

// disputesList shows the disputes of one of payments.DisputeViews: first the answers to file.
func disputesList(ctx context.Context, args []string) error {
	var view string
	o, err := newOps("disputes-list", args, func(fs *flag.FlagSet) {
		fs.StringVar(&view, "view", payments.DisputeViews[0], strings.Join(payments.DisputeViews, ", "))
	})
	if err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		all := []payments.DisputeRow{}
		for after, more := "", true; more; {
			var page []payments.DisputeRow
			if page, more, err = svc.DisputeQueue(ctx, *o.tenant, view, after); err != nil {
				return err
			}
			if all = append(all, page...); more {
				after = page[len(page)-1].ID
			}
		}
		return printJSON(all)
	})
}

// disputeShow prints one dispute with its evidence, as the sponsor needs it.
func disputeShow(ctx context.Context, args []string) error {
	var id string
	o, err := newOps("dispute-show", args, func(fs *flag.FlagSet) { fs.StringVar(&id, "id", "", "dispute ID (dp_…)") })
	if err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		c, err := svc.GetDisputeCase(ctx, *o.tenant, id)
		if err != nil {
			return err
		}
		return printJSON(c)
	})
}

// disputeFiled records that an answer went to the sponsor, under the sponsor's own reference.
func disputeFiled(ctx context.Context, args []string) error {
	var id, reference string
	o, err := newOps("dispute-filed", args, func(fs *flag.FlagSet) {
		fs.StringVar(&id, "id", "", "dispute ID (dp_…)")
		fs.StringVar(&reference, "reference", "", "the sponsor's protocol or case number")
	})
	if err != nil {
		return err
	}
	if err := o.resolveActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		d, err := svc.FileDispute(ctx, *o.tenant, id, reference, *o.actor)
		if err == nil {
			log.Info("dispute filed", "dispute", d.ID, "case", d.NetworkCaseID, "reference", reference, "actor", *o.actor)
		}
		return err
	})
}

func writeOff(ctx context.Context, args []string) error {
	var merchant string
	o, err := newOps("write-off", args, func(fs *flag.FlagSet) { fs.StringVar(&merchant, "merchant", "", "merchant ID") })
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		n, err := svc.WriteOffShortfall(ctx, *o.tenant, merchant, *o.reason, *o.actor)
		if err == nil {
			log.Info("written off", "merchant", merchant, "amount", n)
		}
		return err
	})
}

func reconCard(ctx context.Context, args []string) error {
	var report, date, file string
	o, err := newOps("recon-card", args, func(fs *flag.FlagSet) {
		fs.StringVar(&report, "report", "", "settlement report ID (unique per report)")
		fs.StringVar(&date, "date", time.Now().In(payments.BRT).Format("2006-01-02"), "settlement date (Brasília)")
		fs.StringVar(&file, "file", "", "settlement report CSV")
	})
	if err != nil {
		return err
	}
	day, err := time.ParseInLocation("2006-01-02", date, payments.BRT)
	if err != nil {
		return err
	}
	f, err := os.Open(file) // #nosec G304 -- operator command, file named on its command line
	if err != nil {
		return err
	}
	defer f.Close()
	lines, err := payments.ParseSettlementCSV(f)
	if err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		run, err := svc.ReconcileCardReport(ctx, *o.tenant, report, day, lines)
		if err != nil {
			return err
		}
		return printJSON(run)
	})
}

func reconPix(ctx context.Context, args []string) error {
	var date string
	o, err := newOps("recon-pix", args, func(fs *flag.FlagSet) {
		fs.StringVar(&date, "date", time.Now().In(payments.BRT).AddDate(0, 0, -1).Format("2006-01-02"), "business day (Brasília time)")
	})
	if err != nil {
		return err
	}
	day, err := time.ParseInLocation("2006-01-02", date, payments.BRT)
	if err != nil {
		return err
	}
	c, err := config.Load()
	if err != nil {
		return err
	}
	pix, _, err := pixClients(c)
	if err != nil {
		return err
	}
	if pix == nil {
		return errors.New("PIX_BASE_URL and the PSP credentials are required")
	}
	return withDB(ctx, func(pool *pgxpool.Pool) error {
		svc := payments.New(payments.Config{Env: c.Env, PixKey: c.PixKey}, payments.Deps{Pool: pool, Ledger: ledger.New(pool, log), Pix: pix, Logger: log})
		run, err := svc.ReconcilePix(ctx, *o.tenant, day)
		if err != nil {
			return err
		}
		return printJSON(run)
	})
}

func reconExceptions(ctx context.Context, args []string) error {
	o, err := newOps("recon-exceptions", args, nil)
	if err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		ex, err := svc.OpenExceptions(ctx, *o.tenant)
		if err != nil {
			return err
		}
		return printJSON(ex)
	})
}

func reconResolve(ctx context.Context, args []string) error {
	var id int64
	var resolution string
	o, err := newOps("recon-resolve", args, func(fs *flag.FlagSet) {
		fs.Int64Var(&id, "id", 0, "exception ID (from recon-exceptions)")
		fs.StringVar(&resolution, "resolution", "", "what was done")
	})
	if err != nil {
		return err
	}
	if err := o.resolveActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		return svc.ResolveException(ctx, *o.tenant, id, resolution, *o.actor)
	})
}

func reconAllocate(ctx context.Context, args []string) error {
	var amount int64
	var account string
	o, err := newOps("recon-allocate", args, func(fs *flag.FlagSet) {
		fs.Int64Var(&amount, "amount", 0, "centavos: positive clears cash received, negative clears cash taken")
		fs.StringVar(&account, "to", "", "counter-account, e.g. asset.settlement_bank or liability.merchant_wallet.mer_…")
	})
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		return svc.AllocateSuspense(ctx, *o.tenant, amount, account, *o.reason, *o.actor)
	})
}

// withPlatform builds the service as serve does, from the environment, for the commands
// that need the venues or the platform's identity.
func withPlatform(ctx context.Context, f func(*payments.Service) error) error {
	c, err := config.Load()
	if err != nil {
		return err
	}
	return withDB(ctx, func(pool *pgxpool.Pool) error {
		if err := requireMigrated(ctx, pool); err != nil {
			return err
		}
		ex, err := exchanges(c)
		if err != nil {
			return err
		}
		return f(payments.New(payments.Config{Env: c.Env, PlatformDocument: c.PlatformDocument, ReportingName: c.ReportingName, ReportingURL: c.ReportingURL, SignsElsewhere: c.SignerURL != "" || len(c.ReceiptsSecret) > 0},
			payments.Deps{Pool: pool, Ledger: ledger.New(pool, log), Exchanges: ex, FX: currencyProvider(c), Logger: log}))
	})
}

// nostrRepublish has the running platform send again what it signed in a period: relays lost it, or
// were down for longer than a copy is retried (runbook §4.20).
func nostrRepublish(ctx context.Context, args []string) error {
	var since, until string
	var kind int
	o, err := newPlatformOps("nostr-republish", args, func(fs *flag.FlagSet) {
		fs.StringVar(&since, "since", "", "signed from this moment on (RFC 3339, or a Brasília date)")
		fs.StringVar(&until, "until", "", "signed before this moment (now when absent)")
		fs.IntVar(&kind, "kind", 0, "one kind only: 7711 receipts, 7712 adjustments, 7713 statements, 7715 roots, 7716 heads of the audit trail, 14 messages to merchants")
	})
	if err != nil {
		return err
	}
	moment := func(v string) (time.Time, error) {
		if t, err := time.ParseInLocation("2006-01-02", v, payments.BRT); err == nil {
			return t, nil
		}
		return time.Parse(time.RFC3339, v)
	}
	from, err := moment(since)
	if err != nil {
		return fmt.Errorf("-since: %w", err)
	}
	to := time.Now()
	if until != "" {
		if to, err = moment(until); err != nil {
			return fmt.Errorf("-until: %w", err)
		}
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		n, err := svc.Republish(ctx, from, to, kind, *o.reason, "ops:"+*o.actor)
		if err != nil {
			return err
		}
		return printJSON(map[string]int64{"copies": n})
	})
}

// outcomes lists the payouts, conversions, transfers, sales and orders whose outcome nobody has told.
func outcomes(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("outcomes", flag.ExitOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		open, err := svc.OpenOutcomes(ctx)
		if err != nil {
			return err
		}
		return printJSON(open)
	})
}

// outcomeDecide records what an operator found out at the venue about one of them (runbook §4.19).
func outcomeDecide(ctx context.Context, args []string) error {
	var v payments.Verdict
	var as string
	o, err := newPlatformOps("outcome-decide", args, func(fs *flag.FlagSet) {
		fs.StringVar(&v.ID, "id", "", "po_…, cv_…, cw_…, ip_…, inv_… or the payment's pi_… (from outcomes)")
		fs.IntVar(&v.Part, "part", 0, "an order at B3 with two parts: which one, 1 or 2")
		fs.StringVar(&as, "as", "", "done (the venue carried it out) or failed (it did nothing and will not)")
		fs.StringVar(&v.Ref, "ref", "", "done: the venue's own number for it (a payout: the Pix's end-to-end ID)")
		fs.StringVar(&v.TxID, "txid", "", "done, a withdrawal: the transaction")
		fs.StringVar(&v.Executed, "executed", "", "done, a trade: how much of the asset, or how many shares")
		fs.Int64Var(&v.Reais, "reais", 0, "done, a trade: what that cost or raised in centavos, before fees")
		fs.StringVar(&v.Fee, "fee", "", "done: what the venue charged, e.g. 1.25 (a transfer's in its asset)")
		fs.StringVar(&v.FeeAsset, "fee-asset", "", "done, a trade: what the fee was charged in (BRL when absent)")
	})
	if err != nil {
		return err
	}
	switch as {
	case "done":
		v.Done = true
	case "failed":
	default:
		return errors.New("-as is done or failed")
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	v.Note, v.Actor = *o.reason, "ops:"+*o.actor
	return withPlatform(ctx, func(svc *payments.Service) error {
		status, err := svc.SettleOutcome(ctx, v)
		if err != nil {
			return err
		}
		return printJSON(map[string]string{"id": v.ID, "status": status})
	})
}

// depositDecide and creditDecide record what operations did with coins, or money from abroad, that
// nobody was waiting for (runbook §4.19).
func depositDecide(ctx context.Context, args []string) error {
	return decideArrival(ctx, "deposit-decide", args, (*payments.Service).DecideDeposit)
}

func creditDecide(ctx context.Context, args []string) error {
	return decideArrival(ctx, "credit-decide", args, (*payments.Service).DecideCredit)
}

func decideArrival(ctx context.Context, name string, args []string, decide func(s *payments.Service, ctx context.Context, venue, id, as, merchantID, note, actor string) error) error {
	var ref, as, merchant string
	o, err := newPlatformOps(name, args, func(fs *flag.FlagSet) {
		fs.StringVar(&ref, "id", "", "VENUE/ID, the reference of its reconciliation exception")
		fs.StringVar(&as, "as", "", "returned (sent back at the venue) or credited (given to a merchant)")
		fs.StringVar(&merchant, "merchant", "", "credited: the merchant it was meant for")
	})
	if err != nil {
		return err
	}
	venue, id, ok := strings.Cut(ref, "/")
	if !ok {
		return errors.New("-id is VENUE/ID, as recon-exceptions shows it")
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withPlatform(ctx, func(svc *payments.Service) error {
		return decide(svc, ctx, venue, id, as, merchant, *o.reason, "ops:"+*o.actor)
	})
}

// pixDecide ends a Pix nobody could be credited with (runbook §4.18).
func pixDecide(ctx context.Context, args []string) error {
	var id, as, merchant string
	o, err := newPlatformOps("pix-decide", args, func(fs *flag.FlagSet) {
		fs.StringVar(&id, "id", "", "the Pix's end-to-end ID, the reference of its reconciliation exception")
		fs.StringVar(&as, "as", "", "returned (paid back to its payer), credited (a sale of a merchant) or own (the platform's own money, moved between its accounts)")
		fs.StringVar(&merchant, "merchant", "", "credited: the merchant it was meant for")
	})
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withPlatform(ctx, func(svc *payments.Service) error {
		return svc.DecidePix(ctx, id, as, merchant, *o.reason, "ops:"+*o.actor)
	})
}

// reconCustody compares each venue's balances with the ledger's custody now (the job does
// it every night). Exceptions go to the platform tenant: recon-exceptions -tenant 00000000-0000-0000-0000-000000000000.
func reconCustody(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("recon-custody", flag.ExitOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	return withPlatform(ctx, func(svc *payments.Service) error {
		run, err := svc.ReconcileCustody(ctx, time.Now())
		if err != nil {
			return err
		}
		return printJSON(run)
	})
}

// deCripto writes a month's DeCripto to -out (default decripto-YYYY-MM.txt) for filing at the
// Coleta Nacional, and prints its totals, warnings and SHA-256.
func deCripto(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("decripto", flag.ExitOnError)
	month := fs.String("month", time.Now().AddDate(0, -1, 0).Format("2006-01"), "the month reported, YYYY-MM")
	out := fs.String("out", "", "file to write (default decripto-YYYY-MM.txt)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	m, err := time.Parse("2006-01", *month)
	if err != nil {
		return fmt.Errorf("-month: %w", err)
	}
	m = time.Date(m.Year(), m.Month(), 15, 12, 0, 0, 0, time.FixedZone("BRT", -3*3600))
	return withPlatform(ctx, func(svc *payments.Service) error {
		rep, err := svc.BuildDeCripto(ctx, m)
		if err != nil {
			return err
		}
		name := *out
		if name == "" {
			name = "decripto-" + rep.Period + ".txt"
		}
		if err := os.WriteFile(name, rep.Content, 0o600); err != nil {
			return err
		}
		return printJSON(map[string]any{"file": name, "report": rep})
	})
}

// deCriptoFiled records that a month's file was filed, with the Coleta Nacional's receipt.
func deCriptoFiled(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("decripto-filed", flag.ExitOnError)
	month := fs.String("month", "", "the month reported, YYYY-MM")
	sha := fs.String("sha256", "", "SHA-256 of the file filed (as decripto printed it)")
	receipt := fs.String("receipt", "", "the receipt number the Coleta Nacional gave")
	actor := fs.String("actor", "", "operator's SSO identity")
	if err := fs.Parse(args); err != nil {
		return err
	}
	who, err := operatorIdentity(ctx, *actor)
	if err != nil {
		return err
	}
	*actor = who
	m, err := time.Parse("2006-01", *month)
	if err != nil {
		return fmt.Errorf("-month: %w", err)
	}
	m = time.Date(m.Year(), m.Month(), 15, 12, 0, 0, 0, time.FixedZone("BRT", -3*3600))
	return withPlatform(ctx, func(svc *payments.Service) error {
		return svc.MarkDeCriptoFiled(ctx, m, *sha, *receipt, *actor)
	})
}

// complianceCases lists a tenant's compliance cases: held deposits and travel-rule reviews.
// Deposits no charge matches are the platform's: -tenant 00000000-0000-0000-0000-000000000000.
func complianceCases(ctx context.Context, args []string) error {
	var status *string
	o, err := newOps("compliance-cases", args, func(fs *flag.FlagSet) { status = fs.String("status", "open", "open, released, blocked, closed or all") })
	if err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		cs, _, err := svc.ListCases(ctx, *o.tenant, *status, "", 100)
		if err != nil {
			return err
		}
		return printJSON(cs)
	})
}

// complianceDecide releases or blocks a held deposit, or closes a review (runbook §4.12).
// A release sells a deposit whose charge waited, so it needs the venues: it builds the
// service from the environment as serve does.
func complianceDecide(ctx context.Context, args []string) error {
	var id, action *string
	o, err := newOps("compliance-decide", args, func(fs *flag.FlagSet) {
		id, action = fs.String("case", "", "the case id (cc_…)"), fs.String("action", "", "release, block or close")
	})
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withPlatform(ctx, func(svc *payments.Service) error {
		c, err := svc.DecideCase(ctx, *o.tenant, *id, *action, *o.reason, "ops:"+*o.actor)
		if err != nil {
			return err
		}
		return printJSON(c)
	})
}

// auditVerify walks the audit trail's hash chain and compares it with the heads the platform signed
// and published: the copies in the database and, when it knows whose signature to look for, what the
// relays hold (runbook §6). It exits 1 when the trail was altered.
func auditVerify(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("audit-verify", flag.ExitOnError)
	from := auditFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	return from.service(ctx, func(svc *payments.Service) error {
		c, err := svc.VerifyAuditChain(ctx)
		if err != nil {
			return err
		}
		if err := printJSON(c); err != nil {
			return err
		}
		if !c.OK() {
			return errors.New("the audit trail was altered")
		}
		return nil
	})
}

// auditAccept records why the trail lacks rows whose heads were published, as after a restored backup.
func auditAccept(ctx context.Context, args []string) error {
	var events string
	var from *auditSources
	o, err := newPlatformOps("audit-accept", args, func(fs *flag.FlagSet) {
		from = auditFlags(fs)
		fs.StringVar(&events, "events", "", "the IDs of the missing heads, comma-separated (from audit-verify)")
	})
	if err != nil {
		return err
	}
	if events == "" {
		return errors.New("-events is required")
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return from.service(ctx, func(svc *payments.Service) error {
		return svc.AcceptAuditHeads(ctx, commaList(events), *o.reason, "ops:"+*o.actor)
	})
}

func commaList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' })
}

// auditSources is where the published heads are read, and whose they are.
type auditSources struct{ relays, key *string }

func auditFlags(fs *flag.FlagSet) *auditSources {
	return &auditSources{
		relays: fs.String("relays", "", "where to read the published heads, comma-separated (RELAYS and TRANSPARENCY_MIRRORS when absent)"),
		key:    fs.String("key", "", "the key that signed them, npub or hex (the platform's transparency key when absent)"),
	}
}

func (a *auditSources) service(ctx context.Context, f func(*payments.Service) error) error {
	c, err := config.Read()
	if err != nil {
		return err
	}
	keys := c.FormerTransparencyKeys
	if *a.key != "" {
		k, err := nostr.ParsePublicKey(*a.key)
		if err != nil {
			return fmt.Errorf("-key: %w", err)
		}
		keys = append(keys, k)
	} else if own, err := authors(ctx, c); err != nil {
		return fmt.Errorf("whose heads to look for (or name them with -key): %w", err)
	} else if own.transparency != nil {
		keys = append(keys, own.transparency.Public())
	}
	cfg, relays := payments.Config{Env: c.Env, RootMirrors: c.RootMirrors, TransparencyKeys: keys}, c.Relays
	if *a.relays != "" {
		cfg.RootMirrors, relays = nil, commaList(*a.relays)
	}
	if len(keys) == 0 && len(cfg.RootMirrors)+len(relays) > 0 {
		return errors.New("the relays cannot be compared without knowing whose heads to look for: -key")
	}
	return withDB(ctx, func(pool *pgxpool.Pool) error {
		if err := requireMigrated(ctx, pool); err != nil {
			return err
		}
		return f(payments.New(cfg, payments.Deps{Pool: pool, Ledger: ledger.New(pool, log), Logger: log, Publisher: &receipts.Publisher{Relays: relays}}))
	})
}

// kybShow prints a merchant's full KYB result: the registry's data, every finding and the
// screening (docs/04 §2.5). It is for operators and compliance; partners see only the outcome
// and the findings they can act on.
func kybShow(ctx context.Context, args []string) error {
	var merchant string
	o, err := newOps("kyb", args, func(fs *flag.FlagSet) { fs.StringVar(&merchant, "merchant", "", "merchant ID") })
	if err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		r, err := svc.KYBDetail(ctx, *o.tenant, merchant)
		if err != nil {
			return err
		}
		return printJSON(r)
	})
}

// kybRecheck has the server check a merchant in KYB review again within a minute.
func kybRecheck(ctx context.Context, args []string) error {
	var merchant string
	o, err := newOps("kyb-recheck", args, func(fs *flag.FlagSet) { fs.StringVar(&merchant, "merchant", "", "merchant ID") })
	if err != nil {
		return err
	}
	if err := o.requireActor(ctx); err != nil {
		return err
	}
	return withService(ctx, func(svc *payments.Service) error {
		if err := svc.RequestKYBRecheck(ctx, *o.tenant, merchant, *o.reason, *o.actor); err != nil {
			return err
		}
		fmt.Println("the running platform checks", merchant, "again within a minute; see it with platform kyb")
		return nil
	})
}
