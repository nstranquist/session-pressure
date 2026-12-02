package sessionpressure

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// apfsVolumeHint is the content hint of an APFS volume in hdiutil info.
const apfsVolumeHint = "41504653-0000-11AA-AA11-00306543ECAC"

// diskImageInfo is one attached image from `hdiutil info -plist`.
type diskImageInfo struct {
	ImagePath string
	PID       int
	Entities  []diskImageEntity
}

type diskImageEntity struct {
	Device     string
	MountPoint string
	Hint       string
}

func (image diskImageInfo) ramDisk() bool { return strings.HasPrefix(image.ImagePath, "ram://") }

// parseDiskImages reads the images of `hdiutil info -plist`.
func parseDiskImages(data []byte) ([]diskImageInfo, error) {
	root, err := decodePlist(data)
	if err != nil {
		return nil, err
	}
	top, ok := root.(map[string]any)
	if !ok {
		return nil, errors.New("hdiutil info: top level is not a dictionary")
	}
	list, _ := top["images"].([]any)
	images := make([]diskImageInfo, 0, len(list))
	for _, item := range list {
		fields, ok := item.(map[string]any)
		if !ok {
			continue
		}
		image := diskImageInfo{}
		image.ImagePath, _ = fields["image-path"].(string)
		if pid, ok := fields["hdid-pid"].(int64); ok {
			image.PID = int(pid)
		}
		entities, _ := fields["system-entities"].([]any)
		for _, entry := range entities {
			entity, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			device, _ := entity["dev-entry"].(string)
			mountPoint, _ := entity["mount-point"].(string)
			hint, _ := entity["content-hint"].(string)
			image.Entities = append(image.Entities, diskImageEntity{Device: device, MountPoint: mountPoint, Hint: hint})
		}
		images = append(images, image)
	}
	return images, nil
}

// apfsVolumeOn returns the APFS volume device of the RAM disk that has the
// device, or "".
func apfsVolumeOn(images []diskImageInfo, device string) string {
	for _, image := range images {
		if !image.ramDisk() || !image.hasDevice(device) {
			continue
		}
		for _, entity := range image.Entities {
			if entity.Hint == apfsVolumeHint {
				return entity.Device
			}
		}
	}
	return ""
}

// ramDiskServer returns the process that serves the RAM disk mounted at the
// mount point, or 0.
func ramDiskServer(images []diskImageInfo, mountPoint string) int {
	for _, image := range images {
		if !image.ramDisk() {
			continue
		}
		for _, entity := range image.Entities {
			if entity.MountPoint == mountPoint {
				return image.PID
			}
		}
	}
	return 0
}

func (image diskImageInfo) hasDevice(device string) bool {
	for _, entity := range image.Entities {
		if entity.Device == device {
			return true
		}
	}
	return false
}

// decodePlist decodes an XML property list into maps, slices, strings,
// int64 values and booleans. Real numbers, dates and data stay strings.
func decodePlist(data []byte) (any, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	for {
		token, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("property list: %w", err)
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Local != "plist" {
			return plistValue(decoder, start)
		}
	}
}

func plistValue(decoder *xml.Decoder, start xml.StartElement) (any, error) {
	switch start.Name.Local {
	case "dict":
		out := map[string]any{}
		key, haveKey := "", false
		for {
			token, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			switch element := token.(type) {
			case xml.StartElement:
				if element.Name.Local == "key" {
					if err := decoder.DecodeElement(&key, &element); err != nil {
						return nil, err
					}
					haveKey = true
					continue
				}
				value, err := plistValue(decoder, element)
				if err != nil {
					return nil, err
				}
				if !haveKey {
					return nil, errors.New("property list: dictionary value without a key")
				}
				out[key], haveKey = value, false
			case xml.EndElement:
				return out, nil
			}
		}
	case "array":
		out := []any{}
		for {
			token, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			switch element := token.(type) {
			case xml.StartElement:
				value, err := plistValue(decoder, element)
				if err != nil {
					return nil, err
				}
				out = append(out, value)
			case xml.EndElement:
				return out, nil
			}
		}
	case "true", "false":
		if err := decoder.Skip(); err != nil {
			return nil, err
		}
		return start.Name.Local == "true", nil
	case "integer":
		var text string
		if err := decoder.DecodeElement(&text, &start); err != nil {
			return nil, err
		}
		return strconv.ParseInt(strings.TrimSpace(text), 10, 64)
	default:
		var text string
		if err := decoder.DecodeElement(&text, &start); err != nil {
			return nil, err
		}
		return text, nil
	}
}
