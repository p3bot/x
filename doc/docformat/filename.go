package docformat

import (
	"fmt"
	"strings"

	"github.com/p3bot/x/doc/docaddress"
)

const (
	documentExt      = ".md"
	attachmentMarker = docaddress.ReservedPrefix
)

// DocumentFilename returns the base name of document id named name,
// <id>-<name>.md. An id failing docaddress.IsID is ErrInvalidID; a name
// failing docaddress.CheckName is its *docaddress.NameError.
func DocumentFilename(id, name string) (string, error) {
	if !docaddress.IsID(id) {
		return "", fmt.Errorf("document filename: %w: %q", ErrInvalidID, id)
	}
	if err := docaddress.CheckName(name); err != nil {
		return "", fmt.Errorf("document filename: %w", err)
	}
	return id + "-" + name + documentExt, nil
}

// AttachmentFilename returns the base name of attachment attachment, a
// stem.ext name as docaddress.AttachmentName produces, of document id:
// <id>-att-<stem>.<ext>. An id failing docaddress.IsID is ErrInvalidID; an
// attachment name failing docaddress.CheckAttachmentName is its
// *docaddress.NameError.
func AttachmentFilename(id, attachment string) (string, error) {
	if !docaddress.IsID(id) {
		return "", fmt.Errorf("attachment filename: %w: %q", ErrInvalidID, id)
	}
	if err := docaddress.CheckAttachmentName(attachment); err != nil {
		return "", fmt.Errorf("attachment filename: %w", err)
	}
	return id + "-" + attachmentMarker + attachment, nil
}

// Class is what a path under .docstore/ is.
type Class int

// The classes of a path under .docstore/.
const (
	// ClassNotContent is the store's own entries: config.cue and anything
	// under a named dot-directory, such as .meta. The segments "." and ".."
	// are bad directory names, not dot-directories.
	ClassNotContent Class = iota + 1
	// ClassDocument is <id>-<name>.md.
	ClassDocument
	// ClassAttachment is <id>-att-<stem>.<ext>, with any extension, .md
	// included.
	ClassAttachment
	// ClassInvalid is any other id-prefixed file.
	ClassInvalid
	// ClassUnregistered is a .md file with no id prefix.
	ClassUnregistered
	// ClassOwnerless is any other file with no id prefix.
	ClassOwnerless
)

// String returns the class's name, such as "attachment".
func (c Class) String() string {
	switch c {
	case ClassNotContent:
		return "not-content"
	case ClassDocument:
		return "document"
	case ClassAttachment:
		return "attachment"
	case ClassInvalid:
		return "invalid"
	case ClassUnregistered:
		return "unregistered"
	case ClassOwnerless:
		return "ownerless"
	}
	return fmt.Sprintf("Class(%d)", int(c))
}

// Classification is what Classify found for a path.
type Classification struct {
	Class Class
	// ID is the id prefix of a document, an attachment, or an invalid file.
	ID string
	// Name is a document's name, or an attachment's stem.ext name.
	Name string
	// Suggestion is the base name an invalid file should have, or empty when
	// there is none.
	Suggestion string
	// BadSegments lists, in order, the directory segments of a content path
	// that fail docaddress.CheckName. They do not change the class.
	BadSegments []string
}

// Classify reports what the file at p, a slash-separated path relative to
// .docstore/, is. Only the base name decides a content file's class.
func Classify(p string) Classification {
	if p == ConfigFile {
		return Classification{Class: ClassNotContent}
	}
	base := p
	var bad []string
	if dir, b, ok := strings.CutLast(p, "/"); ok {
		base = b
		for s := range strings.SplitSeq(dir, "/") {
			if s != "." && s != ".." && strings.HasPrefix(s, ".") {
				return Classification{Class: ClassNotContent}
			}
			if docaddress.CheckName(s) != nil {
				bad = append(bad, s)
			}
		}
	}
	c := classifyBase(base)
	c.BadSegments = bad
	return c
}

func classifyBase(base string) Classification {
	id, rest, ok := splitID(base)
	if !ok {
		if strings.HasSuffix(base, documentExt) {
			return Classification{Class: ClassUnregistered}
		}
		return Classification{Class: ClassOwnerless}
	}
	if att, ok := strings.CutPrefix(rest, attachmentMarker); ok && docaddress.CheckAttachmentName(att) == nil {
		return Classification{Class: ClassAttachment, ID: id, Name: att}
	}
	if name, ok := strings.CutSuffix(rest, documentExt); ok && docaddress.CheckName(name) == nil {
		return Classification{Class: ClassDocument, ID: id, Name: name}
	}
	return Classification{Class: ClassInvalid, ID: id, Suggestion: suggest(id, rest)}
}

// splitID splits an id-prefixed base name, <id>-<rest>, into its id and rest.
func splitID(base string) (id, rest string, ok bool) {
	n := docaddress.IDLength
	if len(base) <= n || base[n] != '-' || !docaddress.IsID(base[:n]) {
		return "", "", false
	}
	return base[:n], base[n+1:], true
}

// suggest names the attachment an invalid id-prefixed file should be. A .md
// file gets none: it was meant as a document, and its name is the problem.
// Another case of that extension, such as .MD, gets none either, unless the
// attachment marker shows the file was meant as an attachment.
func suggest(id, rest string) string {
	if strings.HasSuffix(rest, documentExt) {
		return ""
	}
	if !strings.HasPrefix(rest, attachmentMarker) && len(rest) >= len(documentExt) &&
		strings.EqualFold(rest[len(rest)-len(documentExt):], documentExt) {
		return ""
	}
	name, err := docaddress.AttachmentName(strings.TrimPrefix(rest, attachmentMarker))
	if err != nil {
		return ""
	}
	return id + "-" + attachmentMarker + name
}
