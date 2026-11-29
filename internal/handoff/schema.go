package handoff

// PayloadSchema is the embedded JSON Schema for mint.handoff.v1. It is intentionally exported so
// callers can persist or present the exact contract used by ParsePayload.
const PayloadSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://mint.invalid/schemas/handoff-v1.json",
  "title": "Mint structured handoff v1",
  "type": "object",
  "additionalProperties": false,
  "required": ["schemaVersion", "kind", "summary"],
  "properties": {
    "schemaVersion": {"const": "mint.handoff.v1"},
    "kind": {"enum": ["analysis", "context-request", "implementation", "review", "check-result"]},
    "summary": {"type": "string", "minLength": 1, "maxLength": 4096},
    "facts": {
      "type": "array",
      "maxItems": 128,
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["statement", "evidenceRefs"],
        "properties": {
          "statement": {"type": "string", "minLength": 1, "maxLength": 2048},
          "evidenceRefs": {
            "type": "array",
            "minItems": 1,
            "maxItems": 64,
            "uniqueItems": true,
            "items": {"type": "string", "minLength": 1, "maxLength": 256}
          }
        }
      }
    },
    "constraints": {
      "type": "array",
      "maxItems": 64,
      "uniqueItems": true,
      "items": {"type": "string", "minLength": 1, "maxLength": 1024}
    },
    "requestedChecks": {
      "type": "array",
      "maxItems": 64,
      "uniqueItems": true,
      "items": {"type": "string", "minLength": 1, "maxLength": 256}
    },
    "artifactRefs": {
      "type": "array",
      "maxItems": 64,
      "uniqueItems": true,
      "items": {"type": "string", "minLength": 1, "maxLength": 256}
    },
    "requests": {
      "type": "array",
      "maxItems": 64,
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["source", "reason"],
        "properties": {
          "source": {"type": "string", "minLength": 1, "maxLength": 256},
          "reason": {"type": "string", "minLength": 1, "maxLength": 1024}
        }
      }
    }
  },
  "allOf": [
    {
      "if": {"properties": {"kind": {"const": "analysis"}}, "required": ["kind"]},
      "then": {"required": ["facts"], "properties": {"facts": {"minItems": 1}, "requests": {"maxItems": 0}}}
    },
    {
      "if": {"properties": {"kind": {"const": "context-request"}}, "required": ["kind"]},
      "then": {
        "required": ["requests"],
        "properties": {
          "requests": {"minItems": 1},
          "facts": {"maxItems": 0},
          "constraints": {"maxItems": 0},
          "requestedChecks": {"maxItems": 0},
          "artifactRefs": {"maxItems": 0}
        }
      }
    },
    {
      "if": {"properties": {"kind": {"const": "implementation"}}, "required": ["kind"]},
      "then": {"required": ["artifactRefs"], "properties": {"artifactRefs": {"minItems": 1}, "requests": {"maxItems": 0}}}
    },
    {
      "if": {"properties": {"kind": {"const": "review"}}, "required": ["kind"]},
      "then": {"required": ["facts"], "properties": {"facts": {"minItems": 1}, "requests": {"maxItems": 0}}}
    },
    {
      "if": {"properties": {"kind": {"const": "check-result"}}, "required": ["kind"]},
      "then": {
        "required": ["facts", "requestedChecks"],
        "properties": {"facts": {"minItems": 1}, "requestedChecks": {"minItems": 1}, "requests": {"maxItems": 0}}
      }
    }
  ]
}`
