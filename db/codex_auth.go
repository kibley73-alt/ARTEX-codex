package db

import "strings"

// UpdateLLMProfileKey replaces one profile's key (sealed like every other
// key), leaving the key hint and every other column as they are. It serves
// tokens that rotate while the server runs — the ChatGPT sign-in of a
// codex-chatgpt profile, which OpenAI re-issues on every refresh — so the
// next restart starts from the current token instead of one that has been
// rotated out. A missing profile is not an error: the sign-in has nowhere to go.
func (d *DB) UpdateLLMProfileKey(id int64, key string) error {
	sealed, err := sealSecret(colLLMKey, strings.TrimSpace(key))
	if err != nil {
		return err
	}
	_, err = d.Exec(`UPDATE llm_profiles SET api_key=$1 WHERE id=$2`, sealed, id)
	return err
}

// SetLLMProfileKeyHint replaces the non-secret label shown for a profile's
// key. SaveProfile derives it from the key's last characters; a profile whose
// key is not an API key (the ChatGPT sign-in of a codex-chatgpt profile)
// labels itself by account instead.
func (d *DB) SetLLMProfileKeyHint(id int64, hint string) error {
	_, err := d.Exec(`UPDATE llm_profiles SET api_key_hint=$2 WHERE id=$1`, id, strings.TrimSpace(hint))
	return err
}
