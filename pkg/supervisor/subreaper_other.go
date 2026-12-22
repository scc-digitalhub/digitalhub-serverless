// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package supervisor

// BecomeSubreaper does nothing where the kernel has no child subreaper: the
// gateway is the main process of a container only on Linux.
func BecomeSubreaper() error { return nil }
