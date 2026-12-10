package mcpserver

const searchInputSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["query"],
  "properties": {
    "query": {
      "type": "string",
      "minLength": 1,
      "maxLength": 512,
      "description": "Search query string (1 to 512 characters)."
    },
    "vertical": {
      "type": "string",
      "enum": ["auto", "web", "code", "packages", "papers", "discussions", "reference", "docs", "news"],
      "default": "auto",
      "description": "Search vertical category."
    },
    "maxResults": {
      "type": "integer",
      "minimum": 1,
      "maximum": 50,
      "default": 10
    },
    "timeRange": {
      "type": "string",
      "enum": ["any", "day", "week", "month", "year"],
      "default": "any"
    },
    "includeDomains": {
      "type": "array",
      "items": { "type": "string" },
      "maxItems": 20
    },
    "excludeDomains": {
      "type": "array",
      "items": { "type": "string" },
      "maxItems": 20
    },
    "includeEngines": {
      "type": "array",
      "items": { "type": "string" }
    },
    "excludeEngines": {
      "type": "array",
      "items": { "type": "string" }
    },
    "language": {
      "type": "string"
    },
    "region": {
      "type": "string"
    },
    "safeSearch": {
      "type": "string",
      "enum": ["off", "moderate", "strict"],
      "default": "moderate"
    },
    "maxSnippetChars": {
      "type": "integer",
      "minimum": 80,
      "maximum": 2000,
      "default": 320
    },
    "maxResponseChars": {
      "type": "integer",
      "minimum": 2000,
      "maximum": 100000,
      "default": 24000
    },
    "timeoutMs": {
      "type": "integer",
      "minimum": 1000,
      "maximum": 30000,
      "default": 8000
    },
    "noCache": {
      "type": "boolean",
      "default": false
    }
  }
}`

const searchBatchInputSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["queries"],
  "properties": {
    "queries": {
      "type": "array",
      "minItems": 1,
      "maxItems": 10,
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["query"],
        "properties": {
          "query": {
            "type": "string",
            "minLength": 1,
            "maxLength": 512
          },
          "vertical": {
            "type": "string",
            "enum": ["auto", "web", "code", "packages", "papers", "discussions", "reference", "docs", "news"]
          },
          "maxResults": {
            "type": "integer",
            "minimum": 1,
            "maximum": 50
          },
          "timeRange": {
            "type": "string",
            "enum": ["any", "day", "week", "month", "year"]
          },
          "includeDomains": {
            "type": "array",
            "items": { "type": "string" },
            "maxItems": 20
          },
          "excludeDomains": {
            "type": "array",
            "items": { "type": "string" },
            "maxItems": 20
          },
          "includeEngines": {
            "type": "array",
            "items": { "type": "string" }
          },
          "excludeEngines": {
            "type": "array",
            "items": { "type": "string" }
          }
        }
      }
    },
    "vertical": {
      "type": "string",
      "enum": ["auto", "web", "code", "packages", "papers", "discussions", "reference", "docs", "news"],
      "default": "auto"
    },
    "maxResults": {
      "type": "integer",
      "minimum": 1,
      "maximum": 20,
      "default": 5
    },
    "timeRange": {
      "type": "string",
      "enum": ["any", "day", "week", "month", "year"],
      "default": "any"
    },
    "includeDomains": {
      "type": "array",
      "items": { "type": "string" },
      "maxItems": 20
    },
    "excludeDomains": {
      "type": "array",
      "items": { "type": "string" },
      "maxItems": 20
    },
    "includeEngines": {
      "type": "array",
      "items": { "type": "string" }
    },
    "excludeEngines": {
      "type": "array",
      "items": { "type": "string" }
    },
    "timeoutMs": {
      "type": "integer",
      "minimum": 1000,
      "maximum": 60000,
      "default": 15000
    },
    "maxTotalChars": {
      "type": "integer",
      "minimum": 4000,
      "maximum": 500000,
      "default": 80000
    },
    "spillToFiles": {
      "type": "boolean",
      "default": true,
      "description": "When total batch output exceeds 80,000 chars, write full results to temporary files and return compact excerpts plus fullOutputPath."
    },
    "noCache": {
      "type": "boolean",
      "default": false
    }
  }
}`

const lookupInputSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["kind", "target"],
  "properties": {
    "kind": {
      "type": "string",
      "enum": ["package", "repo", "paper", "wiki", "llms_txt"],
      "description": "Entity kind for direct primary-source lookup."
    },
    "target": {
      "type": "string",
      "minLength": 1,
      "maxLength": 512,
      "description": "Package name, owner/repo, DOI/arXiv ID, Wikipedia title, or domain."
    },
    "ecosystem": {
      "type": "string",
      "enum": ["npm", "pypi", "cargo", "go"],
      "description": "Required for package lookups unless target uses eco:name prefix."
    },
    "timeoutMs": {
      "type": "integer",
      "minimum": 1000,
      "maximum": 20000,
      "default": 8000
    },
    "maxChars": {
      "type": "integer",
      "minimum": 1000,
      "maximum": 30000,
      "default": 12000
    },
    "noCache": {
      "type": "boolean",
      "default": false
    }
  }
}`

const enginesInputSchema = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "vertical": {
      "type": "string",
      "enum": ["auto", "web", "code", "packages", "papers", "discussions", "reference", "docs", "news"],
      "description": "Optional vertical filter."
    }
  }
}`
