// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

import * as pulumi from "@pulumi/pulumi";
import { BaseLabels } from "../core/types";

export interface NetworkSpec {
  readonly name: string;
  readonly region: pulumi.Input<string>;
  readonly cidr?: string;
  readonly tags: BaseLabels;
  /** If set, Pulumi imports the existing resource instead of creating it. */
  readonly importId?: string;
}

export interface NetworkOutput {
  readonly networkId: pulumi.Output<string>;
  readonly vpcId: pulumi.Output<string>;
}
