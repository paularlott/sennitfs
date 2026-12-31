package s3

import (
	"bytes"
	"encoding/xml"
	"io"
	"strings"
)

// element is a part of an XML document. Settings are read by way of it, as
// encoding/xml passes over what it doesn't know, and a setting that isn't known
// has to be refused.
type element struct {
	name string
	text string
	in   []*element
}

const maxDepth = 12

func parseXML(data []byte) (*element, error) {
	d := xml.NewDecoder(bytes.NewReader(data))
	var root *element
	var open []*element
	for {
		t, err := d.Token()
		if err == io.EOF && root != nil && len(open) == 0 {
			return root, nil
		}
		if err != nil {
			return nil, errMalformedXML
		}
		switch t := t.(type) {
		case xml.StartElement:
			e := &element{name: t.Name.Local}
			switch {
			case len(open) > 0:
				up := open[len(open)-1]
				up.in = append(up.in, e)
			case root != nil:
				return nil, errMalformedXML
			default:
				root = e
			}
			if open = append(open, e); len(open) > maxDepth {
				return nil, errMalformedXML
			}
		case xml.EndElement:
			e := open[len(open)-1]
			if open = open[:len(open)-1]; len(e.in) > 0 {
				if strings.TrimSpace(e.text) != "" {
					return nil, errMalformedXML
				}
				e.text = ""
			}
		case xml.CharData:
			if len(open) > 0 {
				open[len(open)-1].text += string(t)
			} else if len(bytes.TrimSpace(t)) > 0 {
				return nil, errMalformedXML
			}
		case xml.Directive:
			return nil, errMalformedXML
		}
	}
}

// one returns the only element with a name, nil if there is none.
func (e *element) one(name string) (*element, error) {
	var found *element
	for _, x := range e.in {
		if x.name == name {
			if found != nil {
				return nil, errMalformedXML
			}
			found = x
		}
	}
	return found, nil
}

// only refuses an element that has others in it than these.
func (e *element) only(names ...string) error {
	for _, x := range e.in {
		known := false
		for _, n := range names {
			known = known || n == x.name
		}
		if !known {
			return notImplemented(x.name + " in " + e.name)
		}
	}
	return nil
}

// value is the text of the only element with a name, "" if there is none.
func (e *element) value(name string) (string, error) {
	x, err := e.one(name)
	if err != nil || x == nil {
		return "", err
	}
	if len(x.in) > 0 {
		return "", errMalformedXML
	}
	return strings.TrimSpace(x.text), nil
}

// readTree reads a body that is a document with this root.
func (rq *request) readTree(root string) (*element, error) {
	b, err := rq.body(true)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(b, maxXML+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxXML {
		return nil, errMalformedXML
	}
	e, err := parseXML(data)
	if err == nil && e.name != root {
		err = errMalformedXML
	}
	return e, err
}
