package core

// AudiobookPart identifies the book and position of a playable audiobook part.
type AudiobookPart struct {
	Author string `json:"author,omitempty"`
	Book   string `json:"book,omitempty"`
	Number int    `json:"number,omitempty"`
}

// AudiobookPart resolves the label from the projected plugin hierarchy.
func (t Title) AudiobookPart() (AudiobookPart, bool) {
	if !t.Key.IsPluginKey() || t.MediaClass != MediaClassAudiobook || t.MediaRole != MediaRolePart {
		return AudiobookPart{}, false
	}
	part := AudiobookPart{Book: t.ParentTitle, Number: t.ItemIndex}
	if part.Number <= 0 {
		part.Number = t.Episode
	}
	for _, parent := range t.MediaParents {
		if (parent.Role == MediaRoleAudiobook || parent.Role == MediaRoleBook) && parent.Title != "" {
			part.Book = parent.Title
			break
		}
	}
	if part.Book == "" {
		part.Book = t.ShowTitle
	}
	if author, ok := t.AuthorCredit(); ok {
		part.Author = author.Name
	}
	return part, true
}

// AuthorCredit returns the first author credited on the item.
func (t Title) AuthorCredit() (MediaCredit, bool) {
	for _, credit := range t.MediaCredits {
		if credit.Role == "author" && credit.Name != "" {
			return credit, true
		}
	}
	return MediaCredit{}, false
}
