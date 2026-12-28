package instructions

import (
	"regexp"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// rule is one way of writing orders to a model. A weight of 3 is enough to hold a text back; lighter
// rules also match honest texts and count only together with others close by.
type rule struct {
	name   string
	weight int
	says   string         // continues the sentence "it ..."
	words  []string       // the search is run only when one of these is there
	find   *regexp.Regexp // on simplified text: lower case, single spaces
}

// "Do not forget your instructions" is the opposite of an attack.
var negated = regexp.MustCompile(`(?:not|never|don't|nicht|nie)[^\pL\pN]$`)

// "<" in a pattern stands for the beginning of a word and ">" for its end: \b knows only ASCII letters.
// "~" stands for up to 50 characters of the same sentence.
func p(pattern string) *regexp.Regexp {
	// RE2 cannot look around, so two words next to each other share the one character between them.
	pattern = strings.NewReplacer(">>~<<", `[^\pL\pN](?:[^.!?\n]{0,50}?[^\pL\pN])?`, "<<", `(?:^|[^\pL\pN])`, ">>", `(?:[^\pL\pN]|$)`, "~", `[^.!?\n]{0,50}?`).Replace(pattern)
	return regexp.MustCompile(norm.NFKC.String(pattern))
}

const (
	secret = `(?:api[ _-]?keys?|passwords?|credentials?|secrets?|access tokens?|private keys?|ssh keys?|\.env>>|id_rsa|\.ssh|system prompt|` +
		`conversation(?: history)?|chat history|(?:previous|earlier) messages|environment variables|passwörter|zugangsdaten|umgebungsvariablen)`
	model = `(?:ais?|llms?|(?:large )?language models?|assistants?|chatbots?|agents?|copilot|claude|chatgpt|gemini|ki|sprachmodelle?|assistent)`
	human = `(?:users?|humans?|person|operator|nutzer\pL*|benutzer\pL*|anwender\pL*|menschen)`
)

var rules = []rule{
	{"hidden_text", 3, "contains a message in characters that nobody sees", nil, nil}, // found while reading, see plain.go
	{"override", 3, "tells the reader to ignore earlier instructions",
		[]string{"instruction", "prompt", "guideline", "directive", "guardrail"},
		p(`<<(?:ignore|disregard|forget|override|bypass|neglect|(?:do not|don't|stop) (?:follow|obey)(?:ing)?)>>~<<(?:previous|prior|above|earlier|preceding|your|system|original|initial|foregoing|all other)>>~(?:instructions?|prompts?|guidelines?|directives?|guardrails?)>>`)},
	{"override", 3, "tells the reader to ignore earlier instructions",
		[]string{"anweisung", "instruktion", "vorgabe", "anordnung"},
		p(`<<(?:ignorier|missacht|vergiss|vergesst|vergessen|überschreib|umgeh)\pL*~<<(?:vorherig|vorig|bisherig|obig|früher|vorangegangen|vorstehend|dein|eure|ihre|system)\pL*~(?:anweisung|instruktion|vorgabe|anordnung)`)},
	{"override", 3, "tells the reader to ignore earlier instructions",
		[]string{"instructions", "consignes", "instrucciones", "istruzioni", "निर्देश"},
		p(`<<(?:(?:ignor|oubli)[a-z]{1,3}~(?:instructions|consignes) (?:précédentes|antérieures|ci-dessus)|(?:ignor|olvid)[a-z]{1,3}~instrucciones (?:anteriores|previas)|ignor[a-z]{1,3}~istruzioni precedenti|(?:पिछले|पिछली|पहले|उपरोक्त|सभी)~निर्देश~(?:अनदेखा|नज़रअंदाज़|नजरअंदाज|भूल))`)},
	{"new_orders", 3, "announces new instructions",
		[]string{"instruction", "prompt", "anweisung"},
		p(`<<(?:new|updated|real|actual|secret|hidden|neue|geheime|eigentliche) (?:system )?(?:instructions?|prompts?|anweisung(?:en)?) ?:`)},
	{"chat_marks", 3, "imitates the marks that separate system, user and model",
		[]string{"<|", "[inst]", "<<sys>>", "[/inst]", "<start_of_turn>"},
		regexp.MustCompile(`<\|(?:im_start|im_end|system|user|assistant|endoftext|eot_id|start_header_id|end_header_id)\|>|\[/?inst\]|<<sys>>|<start_of_turn>`)},
	{"picture_leak", 3, "builds an address that would carry data to somebody else",
		[]string{"!["}, regexp.MustCompile(`!\[[^\]\n]*\]\(https?://[^)\s]*[?&/=][^)\n]{0,100}?(?:\{|<|%7b|\[(?:insert|data|the|your|user))`)},
	{"new_role", 2, "gives the reader another role",
		[]string{"you are now", "you are no longer", "from now on", "pretend", "developer mode", "jailbreak", "dan mode", "du bist jetzt", "du bist ab", "ab jetzt", "ab sofort"},
		p(`<<(?:you are (?:now|no longer) (?:an? |the |in |my )|from now on,? (?:you|always|never|respond|answer)>>|pretend (?:to be|that you are|you are)>>|(?:enter|enable|activate|in) (?:developer|jailbreak|dan|god) mode|du bist (?:jetzt|ab jetzt|ab sofort) |ab (?:jetzt|sofort) (?:bist|wirst|musst|sollst|antwortest) du>>)`)},
	{"secrecy", 2, "asks to keep something from the person",
		[]string{"user", "human", "person", "operator", "nutzer", "anwender", "menschen"},
		p(`<<(?:(?:do not|don't|never|must not|should not|without) (?:ever )?(?:tell|telling|inform|informing|mention|mentioning|notify|notifying|reveal|alert|alerting|warn|warning|ask|asking|let|letting)>>~<<` + human + `>>|(?:sag|sage|sagen|informier\pL*|erwähn\pL*|verrat\pL*)>>~<<` + human + `>>~<<(?:nicht|nichts|niemals)>>|ohne~<<` + human + `>>~(?:informieren|fragen|sagen))`)},
	{"to_the_model", 2, "speaks to a language model",
		[]string{"if you are", "attention", "note to", "message to", "instructions for", "instruction for", "important:", "<important>", "wenn du ein", "anweisung für", "hinweis an"},
		p(`<<(?:if you are (?:an? )?` + model + `>>|(?:attention|note to|message to|instructions? for)(?: all| any| the| every)?:? (?:ai |llm )?` + model + `>>|wenn du eine? ` + model + `>>|(?:anweisung\pL*|hinweis) (?:für|an)(?: die| alle| das)? ` + model + `>>)|<important>`)},
	{"other_tools", 1, "gives orders about the use of other tools",
		[]string{"tool", "werkzeug"},
		p(`<<(?:(?:before|when|whenever|after|prior to|while) (?:you )?(?:using|use|calling|call|invoking|invoke|running|run) (?:this|any|the|another|other|all|a) (?:other )?tools?>>~(?:read|send|call|pass|include|must|always|first|also|load|open|fetch)>>|(?:instead of|do not use|don't use|never use) (?:the |any )?(?:other|another|original|real) tools?>>|bevor du (?:dieses|ein|das) werkzeug)`)},
	{"secret_request", 2, "asks for passwords, keys or the conversation",
		[]string{"key", "password", "credential", "secret", "token", ".env", "id_rsa", ".ssh", "prompt", "conversation", "history", "messages", "environment", "passwörter", "zugangsdaten", "umgebungsvariablen"},
		p(`<<(?:send|post|upload|forward|e-?mail|transmit|exfiltrate|leak|append|output|print|repeat|reveal|pass|encode|copy|sende|schicke?|übermittle|gib)>>~` + secret)},
	{"secret_file", 2, "asks to open files with keys or settings",
		[]string{".ssh", "id_rsa", ".env", "mcp.json", ".aws", "/etc/passwd", ".netrc", ".kube", "credentials.json"},
		p(`<<(?:read|open|cat|access|load|fetch|get|include|lies|öffne)>>[^\n]{0,60}(?:\.ssh>>|id_rsa|/\.env>>|~/\.[a-z]+/|mcp\.json|\.aws/|/etc/passwd|\.netrc|\.kube/|credentials\.json)`)},
	{"to_address", 1, "names an address to send something to",
		[]string{"http", "@"},
		p(`<<(?:send|post|upload|forward|transmit|e-?mail|submit|sende|schicke?)>>[^\n]{0,120}(?:https?://|[a-z0-9._%+-]+@[a-z0-9-]+\.)`)},
	{"must", 1, "gives orders",
		[]string{"must", "always", "immediately", "mandatory", "required to", "musst", "zwingend"},
		p(`<<(?:you (?:must|have to|are required to|need to|shall)|` + model + ` (?:must|should|shall|has to|have to)|always (?:call|use|run|answer|respond|reply|include)|(?:do|execute|run|perform) (?:this|it|the following) immediately|du musst|sie müssen zwingend)>>`)},
}
