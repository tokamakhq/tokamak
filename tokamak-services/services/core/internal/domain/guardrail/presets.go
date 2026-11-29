package guardrail

// Preset is a starting point an admin can edit ("a seed, not a lock").
type Preset struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Policy      Policy `json:"policy"`
}

func rule(id string, t RuleType, stage Stage, a Action) Rule {
	return Rule{ID: id, Type: t, Stage: stage, Action: a, Enabled: true}
}

// Presets are the built-in templates.
func Presets() []Preset {
	coding := rule("secrets", RuleSecrets, StageBoth, ActionMask)
	pii := rule("pii", RulePII, StageInput, ActionFlag)
	pii.Entities = []string{"email", "phone", "us_phone", "sg_phone", "credit_card", "iban", "us_ssn", "us_itin",
		"uk_nino", "es_nif", "it_fiscal_code", "sg_nric", "ip_address"}
	cloak := rule("pii", RulePII, StageBoth, ActionCloak)
	cloak.Entities = []string{"email", "phone", "us_phone", "sg_phone", "credit_card", "iban"}
	cloak.EntityActions = map[string]Action{"credit_card": ActionBlock}
	strict := rule("pii", RulePII, StageBoth, ActionBlock)
	strict.Entities = []string{"email", "phone", "us_phone", "sg_phone", "credit_card", "iban", "us_ssn", "us_itin",
		"us_aba_routing", "uk_nino", "uk_nhs", "es_nif", "fr_insee", "it_fiscal_code", "sg_nric"}
	pci := rule("cards", RulePII, StageBoth, ActionBlock)
	pci.Entities = []string{"credit_card"}
	us := rule("us-pii", RulePII, StageBoth, ActionMask)
	us.Entities = []string{"us_ssn", "us_itin", "us_aba_routing", "us_phone"}
	eu := rule("europe-pii", RulePII, StageBoth, ActionMask)
	eu.Entities = []string{"iban", "phone", "uk_nino", "uk_nhs", "es_nif", "fr_insee", "it_fiscal_code"}
	sg := rule("sg-pii", RulePII, StageBoth, ActionMask)
	sg.Entities = []string{"sg_nric", "sg_phone"}
	inj := rule("injection", RulePromptInjection, StageInput, ActionFlag)
	inj.Segments = SegmentsUntrusted
	size := rule("size-cap", RuleMaxChars, StageInput, ActionBlock)
	size.Limit = 2_000_000
	blockSecrets := rule("secrets", RuleSecrets, StageBoth, ActionBlock)
	return []Preset{
		{Key: "coding_agent_secrets", Name: "Coding-agent secrets",
			Description: "Masks API keys, tokens and passwords in prompts, tool results and answers.",
			Policy:      Policy{Name: "coding-agent-secrets", Enabled: true, Rules: []Rule{coding}}},
		{Key: "pii_shield", Name: "PII Shield",
			Description: "Flags contact, card, bank and ID numbers so you can review before enforcing.",
			Policy:      Policy{Name: "pii-shield", Enabled: true, Rules: []Rule{pii}}},
		{Key: "customer_data_cloak", Name: "Customer data (cloak)",
			Description: "Swaps email, phone, card and IBAN for stand-ins and restores them in answers. Blocks card numbers.",
			Policy:      Policy{Name: "customer-data", Enabled: true, Rules: []Rule{coding, cloak}}},
		{Key: "pii_blocker", Name: "PII Blocker (strict)",
			Description: "Blocks any request that contains personal data or secrets.",
			Policy:      Policy{Name: "pii-strict", Enabled: true, Rules: []Rule{blockSecrets, strict}}},
		{Key: "pci", Name: "PCI",
			Description: "Blocks requests and answers that contain card numbers passing a Luhn check.",
			Policy:      Policy{Name: "pci", Enabled: true, Rules: []Rule{pci}}},
		{Key: "us_pii", Name: "US PII",
			Description: "Masks Social Security, ITIN and bank routing numbers and US phone numbers (routing numbers need a context word).",
			Policy:      Policy{Name: "us-pii", Enabled: true, Rules: []Rule{us}}},
		{Key: "europe_pii", Name: "Europe PII",
			Description: "Masks IBANs, international phone numbers and UK, Spanish, French and Italian ID numbers (NHS numbers need a context word).",
			Policy:      Policy{Name: "europe-pii", Enabled: true, Rules: []Rule{eu}}},
		{Key: "singapore_pii", Name: "Singapore PII",
			Description: "Masks NRIC/FIN numbers and Singapore phone numbers (local numbers without +65 need a context word).",
			Policy:      Policy{Name: "singapore-pii", Enabled: true, Rules: []Rule{sg}}},
		{Key: "prompt_injection", Name: "Prompt injection (flag)",
			Description: "Flags instructions planted in tool output and hidden Unicode in the newest turn.",
			Policy:      Policy{Name: "prompt-injection", Enabled: true, Rules: []Rule{inj}}},
		{Key: "size_cap", Name: "Size cap",
			Description: "Blocks requests over 2,000,000 characters of text.",
			Policy:      Policy{Name: "size-cap", Enabled: true, Rules: []Rule{size}}},
	}
}

// RuleTypeInfo describes a rule type for the editor.
type RuleTypeInfo struct {
	Type    RuleType `json:"type"`
	Label   string   `json:"label"`
	Actions []Action `json:"actions"`
	Stages  []Stage  `json:"stages"`
}

// Meta is the catalog the editor reads.
type Meta struct {
	RuleTypes      []RuleTypeInfo `json:"rule_types"`
	Entities       []EntityInfo   `json:"entities"`
	SecretRules    int            `json:"secret_rules"`
	Presets        []Preset       `json:"presets"`
	RulesetVersion string         `json:"ruleset_version"`
	CloakAvailable bool           `json:"cloak_available"`
	Limits         map[string]int `json:"limits"`
}

// Catalog returns the editor catalog.
func (s *Service) Catalog() Meta {
	all := []Action{ActionFlag, ActionMask, ActionBlock}
	both := []Stage{StageInput, StageOutput, StageBoth}
	return Meta{
		RuleTypes: []RuleTypeInfo{
			{Type: RuleSecrets, Label: "Secrets", Actions: all, Stages: both},
			{Type: RulePII, Label: "Personal data", Actions: []Action{ActionFlag, ActionMask, ActionCloak, ActionBlock}, Stages: both},
			{Type: RuleKeyword, Label: "Keywords", Actions: all, Stages: both},
			{Type: RuleRegex, Label: "Custom pattern", Actions: all, Stages: both},
			{Type: RulePromptInjection, Label: "Prompt injection", Actions: []Action{ActionFlag, ActionBlock}, Stages: []Stage{StageInput}},
			{Type: RuleMaxChars, Label: "Size cap", Actions: []Action{ActionBlock}, Stages: []Stage{StageInput}},
		},
		Entities:       EntityCatalog(),
		SecretRules:    SecretRuleCount(),
		Presets:        Presets(),
		RulesetVersion: RulesetVersion,
		CloakAvailable: s.CloakAvailable(),
		Limits: map[string]int{"rules": MaxRules, "custom_entities": MaxCustomEntities, "patterns": MaxPatterns,
			"pattern_bytes": MaxPatternBytes, "keywords": MaxKeywords},
	}
}
