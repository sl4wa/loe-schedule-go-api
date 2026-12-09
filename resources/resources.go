// Package resources embeds the files the binary needs at run time: the Inter
// fonts the schedule images are drawn with and the Ukrainian texts.
package resources

import "embed"

//go:embed fonts/Inter-Bold.ttf fonts/Inter-SemiBold.ttf i18n/uk.tsv
var FS embed.FS
