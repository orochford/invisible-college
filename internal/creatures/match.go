package creatures

// MatchExact is the register creature one of whose names is exactly this name (compared as keys, a leading
// article dropped): "Nessie", "the Loch Ness Monster", "Sásq'ets". Unlike Match it never finds a name inside a
// longer text, so "Yeti expedition of 1951" matches nothing. Nil when none does.
func MatchExact(all []Creature, name string) *Creature {
	k := leadingArticle.ReplaceAllString(Key(name), "")
	if k == "" {
		return nil
	}
	for i := range all {
		for _, n := range all[i].Names() {
			if n == k {
				return &all[i]
			}
		}
	}
	return nil
}
