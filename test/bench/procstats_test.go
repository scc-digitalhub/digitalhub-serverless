// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import "testing"

func TestParseCPUTime(t *testing.T) {
	for text, expected := range map[string]float64{
		"0:00.03":     0.03,
		"1:02.50":     62.5,
		"00:00:07":    7,
		"01:02:03":    3723,
		"2-01:00:00":  2*86400 + 3600,
		"12:34:56.78": 12*3600 + 34*60 + 56.78,
	} {
		if actual := parseCPUTime(text); actual < expected-1e-9 || actual > expected+1e-9 {
			t.Errorf("parseCPUTime(%q) = %v, expected %v", text, actual, expected)
		}
	}
}
