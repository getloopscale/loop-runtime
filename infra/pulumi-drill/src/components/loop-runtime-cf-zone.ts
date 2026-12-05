// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// Plan v1.2 T3.1 — LoopRuntimeCFZone ComponentResource.
//
// Wraps `cloudflare.Zone` with LoopRuntime conventions. Drill convention: zone is
// ephemeral (created + destroyed per drill iteration); accountId from
// secret config.

import * as cloudflare from "@pulumi/cloudflare";
import * as pulumi from "@pulumi/pulumi";

export interface LoopRuntimeCFZoneArgs {
  /** Domain name (e.g., "drill.getloopscale.com"). */
  domain: pulumi.Input<string>;
  /** Cloudflare account ID (typically secret-sourced). */
  accountId: pulumi.Input<string>;
  /** Zone type (default "full"). */
  type?: pulumi.Input<string>;
}

export class LoopRuntimeCFZone extends pulumi.ComponentResource {
  public readonly zone: cloudflare.Zone;
  public readonly id: pulumi.Output<string>;
  public readonly nameServers: pulumi.Output<string[]>;

  constructor(
    name: string,
    args: LoopRuntimeCFZoneArgs,
    opts?: pulumi.ComponentResourceOptions,
  ) {
    super("loop-runtime:dns:CFZone", name, {}, opts);

    this.zone = new cloudflare.Zone(
      name,
      {
        zone: args.domain,
        accountId: args.accountId,
        type: args.type ?? "full",
      },
      { parent: this },
    );

    this.id = this.zone.id;
    this.nameServers = this.zone.nameServers;

    this.registerOutputs({
      id: this.id,
      nameServers: this.nameServers,
    });
  }
}
