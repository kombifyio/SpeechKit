//go:build linux

package voiceagent

import (
	"sort"
	"strconv"
	"strings"
)

// Spoken home commands of an Assist turn ("Licht an", "Küche heller", "Rollo runter", "Wohnzimmer auf 30 Prozent").
//
// parseHomeIntent reads one final transcript with a closed vocabulary and no model: a verb (on, off, brighter,
// dimmer, a percentage, open, close, stop, a scene), a device class (light, cover, scene) and the names around them
// (rooms, devices). Any word it does not know becomes a name, and a name that matches none of the household's devices
// sends the turn back to the agent. resolveHomeIntent then picks the devices: all of the named class in the one named
// room, or the one named device. Several rooms without "alle" are ambiguous and are asked about once; nothing is
// ever switched that the person did not name. Both are total, allocation-light and do no I/O.

type homeVerb int

const (
	homeVerbNone homeVerb = iota
	homeVerbOn
	homeVerbOff
	homeVerbBrighter
	homeVerbDimmer
	homeVerbLevel
	homeVerbOpen
	homeVerbClose
	homeVerbStop
	homeVerbScene
)

type homeClass int

const (
	homeClassNone homeClass = iota
	homeClassLight
	homeClassCover
	homeClassScene
)

const (
	maxHomeIntentWords = 10
	// homeLevelStep is how far "heller" and "dunkler" move a light, in brightness percent.
	homeLevelStep = 25
	// homeLevelFloor keeps "dunkler" from switching a light off.
	homeLevelFloor = 5
	// maxHomeDevices bounds one spoken command; more devices go to the agent.
	maxHomeDevices = 16
)

// homeIntent is one parsed spoken home command.
type homeIntent struct {
	verb  homeVerb
	class homeClass
	level int  // brightness percent of homeVerbLevel
	all   bool // "alle", "überall": every matching room
	and   bool // "Küche und Flur": each part between "und" names its own room or device
	named bool // a class word was spoken ("Licht", "Rollo", "Küchenlicht")
	names []homeName
}

// homeName is one word that names a room or a device. A compound with a class word ("Küchenlicht") also carries its
// stem ("kuechen"): the whole word is tried first, as a device may be called exactly that. part counts the "und"
// before it.
type homeName struct {
	word, stem string
	part       int
}

// parts splits the names at each "und": "Licht in der Küche und Decke im Wohnzimmer" is [Küche] and [Decke, Wohnzimmer].
func (intent homeIntent) parts() [][]homeName {
	var parts [][]homeName
	for _, name := range intent.names {
		for len(parts) <= name.part {
			parts = append(parts, nil)
		}
		parts[name.part] = append(parts[name.part], name)
	}
	return parts
}

// homeDevice is one controllable device of the household as the voice home route lists it.
type homeDevice struct {
	EntityID      string   `json:"entity_id"`
	Kind          string   `json:"kind"`
	Name          string   `json:"name"`
	Area          string   `json:"area"`
	Actions       []string `json:"actions"`
	State         string   `json:"state,omitempty"`
	BrightnessPct *int     `json:"brightness_pct,omitempty"`
	words         []string // normalized words of name and area
	stems         []string // stems of its compound words ("decken" of "Deckenlampe")
	nameKey       string   // the normalized name ("kuecheninsel")
}

// homeCommand is one action on one device.
type homeCommand struct {
	device        *homeDevice
	action        string
	brightnessPct *int
}

// homePlan is what a resolved intent does.
type homePlan struct {
	verb     homeVerb
	class    homeClass
	level    int
	commands []homeCommand
}

// homeGroup is one room (or one device without a room) a command could mean.
type homeGroup struct {
	label        string
	words, stems []string
	devices      []*homeDevice
}

var (
	homeLeadingAddress = map[string]bool{"hey": true, "hi": true, "hallo": true, "ok": true, "okay": true, "kombify": true,
		"kombifi": true, "kombifei": true, "combify": true, "kubi": true, "kuby": true, "companion": true, "kompanion": true}
	homeQuestionStart = map[string]bool{"ist": true, "sind": true, "war": true, "waren": true, "hast": true, "hat": true,
		"habe": true, "is": true, "are": true, "was": true, "were": true, "do": true, "does": true, "did": true, "have": true}
	homeFillers = map[string]bool{
		"mach": true, "mache": true, "machen": true, "macht": true, "schalt": true, "schalte": true, "schalten": true,
		"stell": true, "stelle": true, "stellen": true, "dreh": true, "drehe": true, "drehen": true, "fahr": true,
		"fahre": true, "fahren": true, "setz": true, "setze": true, "bitte": true, "mal": true, "doch": true,
		"jetzt": true, "sofort": true, "gern": true, "gerne": true, "das": true, "die": true, "der": true, "den": true,
		"dem": true, "des": true, "im": true, "in": true, "ins": true, "am": true, "vom": true, "von": true,
		"beim": true, "bei": true, "fuer": true, "mir": true, "uns": true, "wieder": true, "ganz": true,
		"komplett": true, "etwas": true, "bisschen": true, "ein": true, "eine": true, "einen": true, "noch": true,
		"mehr": true, "kannst": true, "koenntest": true, "du": true, "dann": true, "und": true, "prozent": true,
		"please": true, "the": true, "a": true, "turn": true, "switch": true, "set": true, "put": true, "to": true,
		"my": true, "our": true, "can": true, "could": true, "would": true, "you": true, "percent": true,
		"bit": true, "little": true, "of": true, "room": true, "lassen": true, "lass": true, "nach": true,
		"gleich": true, "schnell": true, "kurz": true, "nochmal": true, "now": true, "again": true,
	}
	homeVerbWords = map[string]homeVerb{
		"an": homeVerbOn, "anmachen": homeVerbOn, "anschalten": homeVerbOn, "einschalten": homeVerbOn, "on": homeVerbOn,
		"aus": homeVerbOff, "ausmachen": homeVerbOff, "ausschalten": homeVerbOff, "off": homeVerbOff,
		"heller": homeVerbBrighter, "aufhellen": homeVerbBrighter, "hochdimmen": homeVerbBrighter, "brighter": homeVerbBrighter,
		"dunkler": homeVerbDimmer, "dimmen": homeVerbDimmer, "dimme": homeVerbDimmer, "dimm": homeVerbDimmer,
		"runterdimmen": homeVerbDimmer, "abdunkeln": homeVerbDimmer, "dim": homeVerbDimmer, "dimmer": homeVerbDimmer,
		"darker": homeVerbDimmer,
		"hoch":   homeVerbOpen, "rauf": homeVerbOpen, "herauf": homeVerbOpen, "hinauf": homeVerbOpen,
		"oeffnen": homeVerbOpen, "oeffne": homeVerbOpen, "open": homeVerbOpen, "up": homeVerbOpen, "raise": homeVerbOpen,
		"runter": homeVerbClose, "herunter": homeVerbClose, "hinunter": homeVerbClose,
		"zu": homeVerbClose, "schliessen": homeVerbClose, "schliesse": homeVerbClose, "close": homeVerbClose,
		"down": homeVerbClose, "lower": homeVerbClose,
		"stopp": homeVerbStop, "stop": homeVerbStop, "stoppen": homeVerbStop, "stoppe": homeVerbStop,
		"anhalten": homeVerbStop, "halt": homeVerbStop,
		"aktivieren": homeVerbScene, "aktiviere": homeVerbScene, "starten": homeVerbScene, "starte": homeVerbScene,
		"activate": homeVerbScene,
	}
	homeClassWords = map[string]homeClass{
		"licht": homeClassLight, "lichter": homeClassLight, "lampe": homeClassLight, "lampen": homeClassLight,
		"leuchte": homeClassLight, "leuchten": homeClassLight, "beleuchtung": homeClassLight, "light": homeClassLight,
		"lights": homeClassLight, "lamp": homeClassLight, "lamps": homeClassLight,
		"rollo": homeClassCover, "rollos": homeClassCover, "rolladen": homeClassCover, "rollladen": homeClassCover,
		"rollaeden": homeClassCover, "rolllaeden": homeClassCover, "jalousie": homeClassCover, "jalousien": homeClassCover,
		"markise": homeClassCover, "markisen": homeClassCover, "vorhang": homeClassCover, "vorhaenge": homeClassCover,
		"blinds": homeClassCover, "blind": homeClassCover, "shutter": homeClassCover, "shutters": homeClassCover,
		"curtain": homeClassCover, "curtains": homeClassCover,
		"szene": homeClassScene, "scene": homeClassScene,
	}
	// homeClassSuffixes split a compound ("kuechenlicht", "wohnzimmerlampe") into its stem and class.
	homeClassSuffixes = []string{"beleuchtung", "lichter", "licht", "lampen", "lampe", "leuchten", "leuchte", "rollladen",
		"rolladen", "rollos", "rollo", "jalousien", "jalousie"}
	// homeAnswerFillers are the only words besides room names an answer to "which room?" may hold: "In der Küche
	// bitte", "nur die im Flur". A verb or "lass" makes it a new command or no answer at all.
	homeAnswerFillers = map[string]bool{"das": true, "die": true, "der": true, "den": true, "dem": true, "im": true,
		"in": true, "ins": true, "am": true, "vom": true, "von": true, "beim": true, "bei": true, "bitte": true,
		"nur": true, "ja": true, "the": true, "please": true, "only": true, "just": true, "yes": true, "room": true}
	homeAllWords    = map[string]bool{"alle": true, "allen": true, "alles": true, "ueberall": true, "all": true, "every": true, "everywhere": true}
	homeNumberWords = map[string]int{"null": 0, "zehn": 10, "zwanzig": 20, "dreissig": 30, "vierzig": 40, "fuenfzig": 50,
		"sechzig": 60, "siebzig": 70, "achtzig": 80, "neunzig": 90, "hundert": 100, "einhundert": 100, "zero": 0,
		"ten": 10, "twenty": 20, "thirty": 30, "forty": 40, "fifty": 50, "sixty": 60, "seventy": 70, "eighty": 80,
		"ninety": 90, "hundred": 100, "halb": 50, "half": 50}
)

// homeWords normalizes a transcript or a device name into words (lower case, umlauts folded, punctuation dropped).
func homeWords(text string) []string {
	return strings.Fields(strings.ReplaceAll(normalizeIntentText(text), ",", " "))
}

// parseHomeIntent reads one final transcript; false when it is not a spoken home command.
func parseHomeIntent(transcript string) (homeIntent, bool) {
	if strings.Contains(transcript, "?") {
		return homeIntent{}, false
	}
	words := homeWords(transcript)
	for len(words) > 0 && homeLeadingAddress[words[0]] {
		words = words[1:]
	}
	if len(words) == 0 || len(words) > maxHomeIntentWords || homeOpenEnd[words[len(words)-1]] ||
		questionOpeners[words[0]] || homeQuestionStart[words[0]] {
		return homeIntent{}, false
	}
	var intent homeIntent
	level, hasLevel, halfLevel := 0, false, false
	// A number is a brightness only with its unit: "Lampe 2 an" names a lamp and "Wohnzimmer auf 22" a temperature.
	percent := strings.Contains(transcript, "%")
	for _, word := range words {
		percent = percent || word == "prozent" || word == "percent"
	}
	verbs := map[homeVerb]bool{}
	part, partNamed := 0, false
	for i, word := range words {
		if n, ok := homePercent(word); ok {
			if word == "halb" || word == "half" {
				halfLevel = true
			} else if !percent {
				return homeIntent{}, false
			}
			if hasLevel && n != level {
				return homeIntent{}, false
			}
			level, hasLevel = n, true
			continue
		}
		if homeAllWords[word] {
			intent.all = true
			continue
		}
		if word == "und" || word == "and" {
			// "und" joins parts that each name something: "Licht an und bitte sofort" joins nothing.
			if !partNamed {
				return homeIntent{}, false
			}
			intent.and, part, partNamed = true, part+1, false
			continue
		}
		if (word == "oben" || word == "unten") && i > 0 && words[i-1] == "nach" {
			// "Rollo nach oben"; "Licht oben" names the upstairs.
			verbs[map[string]homeVerb{"oben": homeVerbOpen, "unten": homeVerbClose}[word]] = true
			continue
		}
		if word == "auf" {
			// "auf 30 Prozent" sets a level; "Rollo auf" opens.
			if i+1 < len(words) {
				if _, ok := homePercent(words[i+1]); ok {
					continue
				}
			}
			verbs[homeVerbOpen] = true
			continue
		}
		if word == "ein" && i == len(words)-1 {
			verbs[homeVerbOn] = true
			continue
		}
		if verb, ok := homeVerbWords[word]; ok {
			verbs[verb] = true
			continue
		}
		if class, ok := homeClassWords[word]; ok {
			if intent.class != homeClassNone && intent.class != class {
				return homeIntent{}, false
			}
			intent.class, intent.named = class, true
			continue
		}
		if homeFillers[word] {
			continue
		}
		if len(word) < 2 {
			return homeIntent{}, false
		}
		name := homeName{word: word, part: part}
		if stem, class, ok := homeCompound(word); ok {
			// "Rollo und Küchenlicht runter" names two kinds of device: the agent's.
			if intent.class != homeClassNone && intent.class != class {
				return homeIntent{}, false
			}
			name.stem = stem
			intent.class, intent.named = class, true
		}
		intent.names = append(intent.names, name)
		partNamed = true
	}
	if intent.and && !partNamed {
		return homeIntent{}, false
	}
	if hasLevel {
		// A level is a brightness ("auf 30 Prozent", "30 Prozent an"). With any other verb it is the agent's: "20 Prozent
		// heller" is a step, "Rollo hoch auf 30 Prozent" a position.
		delete(verbs, homeVerbOn)
		if len(verbs) > 0 {
			return homeIntent{}, false
		}
		// "Licht auf halb" names its light.
		if halfLevel && !intent.named {
			return homeIntent{}, false
		}
		verbs[homeVerbLevel] = true
		intent.level = level
	}
	if intent.class == homeClassScene {
		// "Szene Kino", "Szene Kino an", "aktiviere die Szene Kino".
		delete(verbs, homeVerbOn)
		verbs[homeVerbScene] = true
	}
	if len(verbs) != 1 {
		return homeIntent{}, false
	}
	for verb := range verbs {
		intent.verb = verb
	}
	switch intent.verb {
	case homeVerbBrighter, homeVerbDimmer, homeVerbLevel:
		if intent.class != homeClassNone && intent.class != homeClassLight {
			return homeIntent{}, false
		}
		// "Auf 30 Prozent" alone may mean the volume.
		if intent.verb == homeVerbLevel && !intent.named && len(intent.names) == 0 {
			return homeIntent{}, false
		}
		intent.class = homeClassLight
	case homeVerbOpen, homeVerbClose, homeVerbStop:
		if intent.class != homeClassNone && intent.class != homeClassCover {
			return homeIntent{}, false
		}
		// "Stopp" alone stops the speaker, "runter" alone names nothing: a blind is named or its room is.
		if !intent.named && (intent.verb == homeVerbStop || len(intent.names) == 0) {
			return homeIntent{}, false
		}
		intent.class = homeClassCover
	case homeVerbScene:
		if intent.class != homeClassNone && intent.class != homeClassScene {
			return homeIntent{}, false
		}
		intent.class = homeClassScene
		if len(intent.names) == 0 {
			return homeIntent{}, false
		}
	case homeVerbOn, homeVerbOff:
		if intent.class != homeClassNone && intent.class != homeClassLight {
			return homeIntent{}, false
		}
		// "an" alone names nothing; "Stehlampe an" names a device.
		if intent.class == homeClassNone && len(intent.names) == 0 {
			return homeIntent{}, false
		}
	}
	return intent, true
}

// homePercent reads a brightness percentage: digits 0 to 100 or a round number word.
func homePercent(word string) (int, bool) {
	if n, ok := homeNumberWords[word]; ok {
		return n, true
	}
	n, err := strconv.Atoi(word)
	if err != nil || n < 0 || n > 100 {
		return 0, false
	}
	return n, true
}

// homeCompound splits a compound with a class word ("kuechenlicht") into its stem ("kuechen") and class.
func homeCompound(word string) (string, homeClass, bool) {
	for _, suffix := range homeClassSuffixes {
		if stem, ok := strings.CutSuffix(word, suffix); ok && len(stem) >= 3 {
			return stem, homeClassWords[suffix], true
		}
	}
	return "", homeClassNone, false
}

// homeIndexWords are the words a device or room is known by, and the stems of its compound words.
func homeIndexWords(texts ...string) (words, stems []string) {
	for _, text := range texts {
		words = append(words, homeWords(text)...)
	}
	for _, word := range words {
		if stem, _, ok := homeCompound(word); ok {
			stems = append(stems, stem)
		}
	}
	return words, stems
}

// prepareHomeDevices indexes the words of each device's name and room.
func prepareHomeDevices(devices []homeDevice) []homeDevice {
	for i := range devices {
		devices[i].words, devices[i].stems = homeIndexWords(devices[i].Name, devices[i].Area)
		devices[i].nameKey = strings.Join(homeWords(devices[i].Name), " ")
	}
	return devices
}

// homeRoomSuffixes end a room's name that is also said without them ("Bad" for "Badezimmer", "Kinder" for
// "Kinderzimmer").
var homeRoomSuffixes = []string{"ezimmer", "zimmer", "raum", "stube", "room"}

// homeSameWord compares two words up to a German ending ("kueche" and "kuechen").
func homeSameWord(a, b string) bool { return a == b || homeStem(a) == homeStem(b) }

// homeWordMatches compares a spoken word with a word of a device's name or room: the same word, or a room's name
// without its "-zimmer". Nothing else that merely begins alike matches: the "Gartenhaus" is not the "Garten".
func homeWordMatches(spoken, known string) bool {
	if homeSameWord(spoken, known) {
		return true
	}
	for _, suffix := range homeRoomSuffixes {
		if known == spoken+suffix {
			return true
		}
	}
	return false
}

func homeStem(word string) string {
	if len(word) <= 4 {
		return word
	}
	for _, ending := range []string{"en", "er", "es", "e", "n", "s"} {
		if stem, ok := strings.CutSuffix(word, ending); ok && len(stem) >= 4 {
			return stem
		}
	}
	return word
}

// match is how closely a spoken name names a device.
func (d *homeDevice) match(name homeName) int { return homeNameScore(name, d.words, d.stems) }

// homeNameScore is how closely a spoken name names something known by words and compound stems: 3 one of its words;
// 2 a compound's stem on either side ("kuechen" of "Küchenlicht" for the "Küche", "Decke" for the "Deckenlampe");
// 1 a room's name without its "-zimmer"; 0 none.
func homeNameScore(name homeName, words, stems []string) int {
	best := 0
	for _, known := range words {
		switch {
		case homeSameWord(name.word, known):
			return 3
		case name.stem != "" && homeSameWord(name.stem, known):
			best = max(best, 2)
		case homeWordMatches(name.word, known) || (name.stem != "" && homeWordMatches(name.stem, known)):
			best = max(best, 1)
		}
	}
	for _, known := range stems {
		if homeSameWord(name.word, known) || (name.stem != "" && homeSameWord(name.stem, known)) {
			best = max(best, 2)
		}
	}
	return best
}

func (d *homeDevice) can(action string) bool {
	for _, allowed := range d.Actions {
		if allowed == action {
			return true
		}
	}
	return false
}

func (d *homeDevice) isClass(class homeClass) bool {
	switch class {
	case homeClassLight:
		return d.Kind == "light"
	case homeClassCover:
		return d.Kind == "cover"
	case homeClassScene:
		return d.Kind == "scene"
	}
	return false
}

// homeAction is the generic action a verb takes on a device of its class.
func homeAction(verb homeVerb) string {
	switch verb {
	case homeVerbOn:
		return "light.turn_on"
	case homeVerbOff:
		return "light.turn_off"
	case homeVerbBrighter, homeVerbDimmer, homeVerbLevel:
		return "light.brightness"
	case homeVerbOpen:
		return "cover.open"
	case homeVerbClose:
		return "cover.close"
	case homeVerbStop:
		return "cover.stop"
	case homeVerbScene:
		return "scene.activate"
	}
	return ""
}

// homeResolution is the outcome of matching an intent against the household's devices.
type homeResolution struct {
	plan     *homePlan
	question []homeGroup // several rooms fit: ask which one
}

// resolveHomeIntent picks the devices an intent names. ok is false when it names a device or room the household does
// not have, or one that cannot do what was asked: the agent answers then.
func resolveHomeIntent(intent homeIntent, devices []homeDevice) (homeResolution, bool) {
	return resolveHomeIntentInArea(intent, devices)
}

// resolveHomeIntentInArea resolves a parsed home command and, when multiple
// rooms match an unqualified command (e.g. "Licht an") and defaultAreas
// (speaking device's room_name / area_id) uniquely identifies one room group,
// resolves directly to that room instead of asking "which room?".
func resolveHomeIntentInArea(intent homeIntent, devices []homeDevice, defaultAreas ...string) (homeResolution, bool) {
	action := homeAction(intent.verb)
	if intent.verb == homeVerbLevel && intent.level == 0 {
		// "auf 0 Prozent" switches the light off (planHomeCommands): only a light that can be switched off.
		action = "light.turn_off"
	}
	// "Kücheninsel an" names a light by its whole name; "Wohnzimmer an" names no device and is the agent's.
	byName := intent.class == homeClassNone
	spoken := make([]string, 0, len(intent.names))
	for _, name := range intent.names {
		spoken = append(spoken, name.word)
	}
	var candidates []*homeDevice
	for i := range devices {
		if byName {
			if devices[i].Kind == "light" && devices[i].can(action) && devices[i].nameKey == strings.Join(spoken, " ") {
				candidates = append(candidates, &devices[i])
			}
			continue
		}
		if devices[i].isClass(intent.class) && devices[i].can(action) {
			candidates = append(candidates, &devices[i])
		}
	}
	if len(candidates) == 0 {
		return homeResolution{}, false
	}
	selected := candidates
	if len(intent.names) > 0 && !byName {
		selected = selectHomeDevices(intent, candidates)
		if selected == nil {
			return homeResolution{}, false
		}
	}
	if len(selected) == 0 || len(selected) > maxHomeDevices || (intent.class == homeClassScene && len(selected) > 1) {
		return homeResolution{}, false
	}
	groups := groupHomeDevices(selected)
	hasAreaHint := false
	for _, raw := range defaultAreas {
		if strings.Join(homeWords(raw), " ") != "" {
			hasAreaHint = true
			break
		}
	}
	if !intent.all && !intent.and && len(intent.names) == 0 && hasAreaHint {
		if matched := matchHomeGroupByArea(groups, defaultAreas); len(matched) == 1 {
			plan, ok := planHomeCommands(intent, matched[0].devices)
			if ok {
				return homeResolution{plan: plan}, true
			}
		}
		// Speaking device knows its room, but no matching group exists in that room:
		// never silently toggle another room's devices; ask for clarification instead.
		return homeResolution{question: groups}, true
	}
	if len(groups) > 1 && !intent.all && !intent.and {
		return homeResolution{question: groups}, true
	}
	plan, ok := planHomeCommands(intent, selected)
	if !ok {
		return homeResolution{}, false
	}
	return homeResolution{plan: plan}, true
}

func matchHomeGroupByArea(groups []homeGroup, defaultAreas []string) []homeGroup {
	areaKeys := make(map[string]struct{}, len(defaultAreas))
	for _, raw := range defaultAreas {
		if norm := strings.Join(homeWords(raw), " "); norm != "" {
			areaKeys[norm] = struct{}{}
		}
	}
	if len(areaKeys) == 0 {
		return nil
	}
	var matched []homeGroup
	for _, g := range groups {
		gNorm := strings.Join(homeWords(g.label), " ")
		if gNorm == "" {
			continue
		}
		if _, ok := areaKeys[gNorm]; ok {
			matched = append(matched, g)
		}
	}
	return matched
}

// selectHomeDevices keeps the devices the spoken names name. With "und" each part names its own room or device on its
// own ("Licht in der Küche und Decke im Wohnzimmer" is the kitchen's lights and the living room's ceiling light), and a
// part that names nothing, or several rooms, sends the whole command to the agent. nil when a name names nothing
// ("Licht im Keller an" without a cellar is the agent's).
func selectHomeDevices(intent homeIntent, candidates []*homeDevice) []*homeDevice {
	if !intent.and {
		return selectHomePart(intent.names, candidates)
	}
	seen := map[*homeDevice]bool{}
	var selected []*homeDevice
	for _, names := range intent.parts() {
		part := selectHomePart(names, candidates)
		if len(part) == 0 || len(groupHomeDevices(part)) != 1 {
			return nil
		}
		for _, device := range part {
			if !seen[device] {
				seen[device] = true
				selected = append(selected, device)
			}
		}
	}
	return selected
}

// selectHomePart keeps the devices every name names, and of those the ones each name names most closely:
// "Kücheninsel" is the island light, not every light of the kitchen it begins with.
func selectHomePart(names []homeName, candidates []*homeDevice) []*homeDevice {
	if len(names) == 0 {
		return nil
	}
	scores := make([][]int, len(candidates))
	best := make([]int, len(names))
	var kept []int
	for i, device := range candidates {
		scores[i] = make([]int, len(names))
		all := true
		for j, name := range names {
			scores[i][j] = device.match(name)
			all = all && scores[i][j] > 0
		}
		if !all {
			continue
		}
		kept = append(kept, i)
		for j := range names {
			best[j] = max(best[j], scores[i][j])
		}
	}
	var selected []*homeDevice
	for _, i := range kept {
		closest := true
		for j := range names {
			closest = closest && scores[i][j] == best[j]
		}
		if closest {
			selected = append(selected, candidates[i])
		}
	}
	return selected
}

// groupHomeDevices groups devices by room; a device without a room is its own group.
func groupHomeDevices(devices []*homeDevice) []homeGroup {
	index := map[string]int{}
	var groups []homeGroup
	for _, device := range devices {
		label := strings.TrimSpace(device.Area)
		if label == "" {
			label = strings.TrimSpace(device.Name)
		}
		key := strings.Join(homeWords(label), " ")
		if at, ok := index[key]; ok {
			groups[at].devices = append(groups[at].devices, device)
			continue
		}
		index[key] = len(groups)
		words, stems := homeIndexWords(label)
		groups = append(groups, homeGroup{label: label, words: words, stems: stems, devices: []*homeDevice{device}})
	}
	sort.SliceStable(groups, func(i, j int) bool { return len(groups[i].devices) > len(groups[j].devices) })
	return groups
}

// planHomeCommands turns an intent on chosen devices into commands; "heller" and "dunkler" step from each light's
// current brightness and are not planned for a light whose state is unknown.
func planHomeCommands(intent homeIntent, devices []*homeDevice) (*homePlan, bool) {
	plan := &homePlan{verb: intent.verb, class: intent.class, level: intent.level}
	action := homeAction(intent.verb)
	for _, device := range devices {
		command := homeCommand{device: device, action: action}
		switch intent.verb {
		case homeVerbLevel:
			if intent.level == 0 {
				command.action = "light.turn_off"
				break
			}
			level := intent.level
			command.brightnessPct = &level
		case homeVerbBrighter, homeVerbDimmer:
			current, known := device.currentLevel()
			if !known {
				return nil, false
			}
			level := current + homeLevelStep
			if intent.verb == homeVerbDimmer {
				level = max(homeLevelFloor, current-homeLevelStep)
			}
			level = min(100, level)
			command.brightnessPct = &level
			plan.level = level
		}
		plan.commands = append(plan.commands, command)
	}
	return plan, len(plan.commands) > 0
}

// Turning a lamp on can restore any previous brightness. Its state alone
// never establishes a level unless the light is off.
func (d *homeDevice) currentLevel() (int, bool) {
	switch d.State {
	case "off":
		return 0, true
	case "on":
		if d.BrightnessPct != nil && *d.BrightnessPct >= 0 && *d.BrightnessPct <= 100 {
			return *d.BrightnessPct, true
		}
	}
	return 0, false
}

// pickHomeGroup reads the answer to "which room?" for a command on devices of class: one offered room, several joined
// by "und", or "alle" on its own. Every other word must be a filler: a verb ("Küche aus"), a "nein", a question, another
// kind of device or a word that names no offered room makes it no answer, and the turn is read as a new one.
func pickHomeGroup(transcript string, class homeClass, groups []homeGroup) ([]*homeDevice, bool) {
	if strings.Contains(transcript, "?") {
		return nil, false
	}
	words := homeWords(transcript)
	for len(words) > 0 && homeLeadingAddress[words[0]] {
		words = words[1:]
	}
	if len(words) == 0 || len(words) > maxHomeIntentWords {
		return nil, false
	}
	all := false
	parts := [][]homeName{nil}
	for _, word := range words {
		switch {
		case word == "und" || word == "and":
			parts = append(parts, nil)
		case homeAllWords[word]:
			all = true
		case homeAnswerFillers[word]:
		case word == "auf" || word == "ein" || word == "nach" || homeVerbWords[word] != homeVerbNone:
			return nil, false
		case homeClassWords[word] != homeClassNone:
			if homeClassWords[word] != class {
				return nil, false
			}
		default:
			name := homeName{word: word}
			if stem, compound, ok := homeCompound(word); ok {
				if compound != class {
					return nil, false
				}
				name.stem = stem
			}
			parts[len(parts)-1] = append(parts[len(parts)-1], name)
		}
	}
	var chosen []*homeDevice
	if all {
		// "alle" alone: "alle außer der Küche" and "alles klar" are not answers.
		if len(parts) != 1 || len(parts[0]) != 0 {
			return nil, false
		}
		for _, group := range groups {
			chosen = append(chosen, group.devices...)
		}
		return chosen, len(chosen) > 0 && len(chosen) <= maxHomeDevices
	}
	picked := map[int]bool{}
	for _, names := range parts {
		at, ok := pickOneHomeGroup(names, groups)
		if !ok || picked[at] {
			return nil, false
		}
		picked[at] = true
		chosen = append(chosen, groups[at].devices...)
	}
	return chosen, len(chosen) > 0 && len(chosen) <= maxHomeDevices
}

// pickOneHomeGroup is the one offered room all names name, the closest when several do ("Küche" when "Küche" and
// "Kücheninsel" were offered); false when none or several fit equally.
func pickOneHomeGroup(names []homeName, groups []homeGroup) (int, bool) {
	if len(names) == 0 {
		return 0, false
	}
	at, best, ties := 0, 0, 0
	for i, group := range groups {
		total := 0
		for _, name := range names {
			score := homeNameScore(name, group.words, group.stems)
			if score == 0 {
				total = 0
				break
			}
			total += score
		}
		switch {
		case total > best:
			at, best, ties = i, total, 1
		case total == best && total > 0:
			ties++
		}
	}
	return at, best > 0 && ties == 1
}
