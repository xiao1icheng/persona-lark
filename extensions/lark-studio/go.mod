module lark-studio

go 1.24

require github.com/nwverse/persona/sdk/go v0.0.0

// The SDK is a copy in this directory (personad extension new, scripts/gen/sync-sdk.sh in an extension repository).
replace github.com/nwverse/persona/sdk/go => ./sdk/go
