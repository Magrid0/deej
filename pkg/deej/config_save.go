package deej

import (
	"bytes"
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

// configSettings are changes to the config file. Anything left out stays as it is
type configSettings struct {

	// by slider. an empty value removes the setting for that slider
	SliderMapping map[int][]string `json:"slider_mapping"`
	SliderNames   map[int]string   `json:"slider_names"`
	SliderColors  map[int]string   `json:"slider_colors"`

	// in degrees, see CanonicalConfig
	SliderAlignment map[int]int `json:"slider_alignment"`

	InvertSliders  *bool   `json:"invert_sliders"`
	NoiseReduction *string `json:"noise_reduction"`
	COMPort        *string `json:"com_port"`

	DimOtherMonitors *bool `json:"dim_other_monitors"`
}

const (
	configBackupFilepath = userConfigFilepath + ".bak"

	maxSliderIndex  = 63
	maxSettingChars = 200
)

var colorPattern = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// text that means something else in older versions of YAML, which is what the config is read with
var ambiguousTextPattern = regexp.MustCompile(`(?i)^(y|n|yes|no|on|off|true|false|null|~|[-+.]?[0-9].*)$`)

func isValidAlignment(degrees int) bool {
	return degrees >= -180 && degrees <= 180
}

func (settings *configSettings) validate() error {
	checkText := func(what string, value string) error {
		if len([]rune(value)) > maxSettingChars {
			return fmt.Errorf("%s is too long", what)
		}
		if strings.IndexFunc(value, unicode.IsControl) != -1 {
			return fmt.Errorf("%s contains invalid characters", what)
		}
		return nil
	}

	checkSlider := func(slider int) error {
		if slider < 0 || slider > maxSliderIndex {
			return fmt.Errorf("invalid slider number %d", slider)
		}
		return nil
	}

	for slider, targets := range settings.SliderMapping {
		if err := checkSlider(slider); err != nil {
			return err
		}
		for _, target := range targets {
			if strings.TrimSpace(target) == "" {
				return errors.New("app name is empty")
			}
			if err := checkText("app name", target); err != nil {
				return err
			}
		}
	}

	for slider, name := range settings.SliderNames {
		if err := checkSlider(slider); err != nil {
			return err
		}
		if err := checkText("name", name); err != nil {
			return err
		}
	}

	for slider, color := range settings.SliderColors {
		if err := checkSlider(slider); err != nil {
			return err
		}
		if color != "" && !colorPattern.MatchString(color) {
			return fmt.Errorf("invalid color %q", color)
		}
	}

	for slider, degrees := range settings.SliderAlignment {
		if err := checkSlider(slider); err != nil {
			return err
		}
		if !isValidAlignment(degrees) {
			return fmt.Errorf("invalid alignment %d", degrees)
		}
	}

	if level := settings.NoiseReduction; level != nil {
		if *level != "low" && *level != "default" && *level != "high" {
			return fmt.Errorf("invalid noise reduction level %q", *level)
		}
	}

	if port := settings.COMPort; port != nil {
		if strings.TrimSpace(*port) == "" {
			return errors.New("port is empty")
		}
		if err := checkText("port", *port); err != nil {
			return err
		}
	}

	return nil
}

// save changes settings in the config file. The changes are applied by the
// regular reload that this causes. Anything else in the file is kept, including
// comments and manual changes that haven't been loaded yet.
func (cc *CanonicalConfig) save(settings configSettings) error {
	if err := settings.validate(); err != nil {
		return err
	}

	cc.saveLock.Lock()
	defer cc.saveLock.Unlock()

	// replace the actual file, and not the symlink to it
	path, err := filepath.EvalSymlinks(userConfigFilepath)
	if err != nil {
		return fmt.Errorf("find config file: %w", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("read config file: %w", err)
	}

	previous, err := ioutil.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config file: %w", err)
	}

	updated, err := updateConfig(previous, settings)
	if err != nil {
		return err
	}

	if bytes.Equal(previous, updated) {
		return nil
	}

	if err := replaceFile(configBackupFilepath, previous, info.Mode()); err != nil {
		return fmt.Errorf("back up config file: %w", err)
	}

	cc.lock.Lock()
	cc.savedByUs = true
	cc.lock.Unlock()

	if err := replaceFile(path, updated, info.Mode()); err != nil {
		cc.wasSavedByUs()
		return fmt.Errorf("write config file: %w", err)
	}

	return nil
}

// replaceFile writes a file in a way that never leaves an incomplete one behind
func replaceFile(path string, content []byte, mode os.FileMode) error {
	file, err := ioutil.TempFile(filepath.Dir(path), "."+filepath.Base(path)+"-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name()) // fails if everything goes well

	_, err = file.Write(content)
	if err == nil {
		err = file.Chmod(mode.Perm())
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}

	return os.Rename(file.Name(), path)
}

func updateConfig(content []byte, settings configSettings) ([]byte, error) {
	document := yaml.Node{}
	if err := yaml.Unmarshal(content, &document); err != nil {
		return nil, fmt.Errorf("the config file has a mistake in it, fix that first: %w", err)
	}

	// an empty file
	if document.Kind == 0 {
		document = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}

	root := document.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("the config file doesn't contain any settings")
	}

	sections := []struct {
		key    string
		values map[int]*yaml.Node
	}{
		{configKeySliderMapping, map[int]*yaml.Node{}},
		{configKeySliderNames, map[int]*yaml.Node{}},
		{configKeySliderColors, map[int]*yaml.Node{}},
		{configKeySliderAlignment, map[int]*yaml.Node{}},
	}

	for slider, targets := range settings.SliderMapping {
		sections[0].values[slider] = targetsNode(targets)
	}
	for slider, name := range settings.SliderNames {
		sections[1].values[slider] = optionalStringNode(strings.TrimSpace(name))
	}
	for slider, color := range settings.SliderColors {
		sections[2].values[slider] = optionalStringNode(color)
	}
	for slider, degrees := range settings.SliderAlignment {
		sections[3].values[slider] = nil
		if degrees != 0 {
			sections[3].values[slider] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(degrees)}
		}
	}

	for _, section := range sections {
		if len(section.values) == 0 {
			continue
		}

		if err := setSliderValues(root, section.key, section.values); err != nil {
			return nil, err
		}
	}

	if settings.InvertSliders != nil {
		value := strconv.FormatBool(*settings.InvertSliders)
		setMappingValue(root, configKeyInvertSliders, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: value})
	}
	if settings.DimOtherMonitors != nil {
		value := strconv.FormatBool(*settings.DimOtherMonitors)
		setMappingValue(root, configKeyDimOtherMonitors, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: value})
	}
	if settings.NoiseReduction != nil {
		setMappingValue(root, configKeyNoiseReductionLevel, stringNode(*settings.NoiseReduction))
	}
	if settings.COMPort != nil {
		setMappingValue(root, configKeyCOMPort, stringNode(*settings.COMPort))
	}

	buffer := bytes.Buffer{}
	encoder := yaml.NewEncoder(&buffer)
	encoder.SetIndent(2)
	if err := encoder.Encode(&document); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}

	return restoreEmptyLines(content, buffer.Bytes()), nil
}

// restoreEmptyLines puts back empty lines between sections, which the yaml
// encoder drops. This only looks at lines without indentation, since these can't
// be a part of a value.
func restoreEmptyLines(original []byte, updated []byte) []byte {

	// comments are recognized by their text, and settings by their key
	identify := func(line string) string {
		if line == "" || line[0] == ' ' || line[0] == '#' {
			return line
		}

		return strings.SplitN(line, ":", 2)[0]
	}

	result := strings.Split(string(updated), "\n")
	position := 0
	previousWasEmpty := false

	for _, line := range strings.Split(string(original), "\n") {
		line = strings.TrimRight(line, " \r")

		if line == "" {
			previousWasEmpty = true
			continue
		}

		if line[0] != ' ' {
			for i := position; i < len(result); i++ {
				if identify(result[i]) != identify(line) {
					continue
				}

				if previousWasEmpty && i > 0 && result[i-1] != "" {
					result = append(result[:i], append([]string{""}, result[i:]...)...)
					i++
				}

				position = i + 1
				break
			}
		}

		previousWasEmpty = false
	}

	return []byte(strings.Join(result, "\n"))
}

func stringNode(value string) *yaml.Node {
	node := &yaml.Node{}
	node.SetString(value)
	if ambiguousTextPattern.MatchString(value) {
		node.Style = yaml.DoubleQuotedStyle
	}

	return node
}

func optionalStringNode(value string) *yaml.Node {
	if value == "" {
		return nil
	}

	return stringNode(value)
}

func targetsNode(targets []string) *yaml.Node {
	switch len(targets) {
	case 0:
		return nil
	case 1:
		return stringNode(strings.TrimSpace(targets[0]))
	}

	node := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Style: yaml.FlowStyle}
	for _, target := range targets {
		node.Content = append(node.Content, stringNode(strings.TrimSpace(target)))
	}

	return node
}

// setMappingValue sets a value in a mapping, which adds it if necessary
func setMappingValue(mapping *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			value.LineComment = mapping.Content[i+1].LineComment
			mapping.Content[i+1] = value
			return
		}
	}

	mapping.Content = append(mapping.Content, stringNode(key), value)
}

// setSliderValues sets values in a section of the config that has slider numbers
// as its keys. A nil value removes that slider from it.
func setSliderValues(root *yaml.Node, key string, values map[int]*yaml.Node) error {
	var section *yaml.Node

	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == key {
			section = root.Content[i+1]
		}
	}

	switch {
	case section == nil || section.Tag == "!!null":
		section = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setMappingValue(root, key, section)
	case section.Kind != yaml.MappingNode:
		return fmt.Errorf("%s in the config file isn't a list of sliders", key)
	}

	for slider := 0; slider <= maxSliderIndex; slider++ {
		value, ok := values[slider]
		if !ok {
			continue
		}

		if value != nil {
			setSliderValue(section, slider, value)
			continue
		}

		for i := 0; i+1 < len(section.Content); i += 2 {
			if section.Content[i].Value == strconv.Itoa(slider) {
				section.Content = append(section.Content[:i], section.Content[i+2:]...)
				break
			}
		}
	}

	return nil
}

func setSliderValue(section *yaml.Node, slider int, value *yaml.Node) {
	position := len(section.Content)

	for i := 0; i+1 < len(section.Content); i += 2 {
		other, err := strconv.Atoi(section.Content[i].Value)
		if err != nil {
			continue
		}

		if other == slider {
			value.LineComment = section.Content[i+1].LineComment
			section.Content[i+1] = value
			return
		}

		// keep them sorted
		if other > slider && i < position {
			position = i
		}
	}

	key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(slider)}
	added := append([]*yaml.Node{key, value}, section.Content[position:]...)
	section.Content = append(section.Content[:position:position], added...)
}

// describe returns the current settings for the control server
func (cc *CanonicalConfig) describe() configMessage {
	cc.lock.RLock()
	defer cc.lock.RUnlock()

	message := configMessage{
		Type:           topicConfig,
		Sliders:        map[int]sliderSettings{},
		InvertSliders:  cc.InvertSliders,
		NoiseReduction: cc.NoiseReductionLevel,
		COMPort:        cc.ConnectionInfo.COMPort,

		DimOtherMonitors: cc.DimOtherMonitors,
	}

	if message.NoiseReduction != "low" && message.NoiseReduction != "high" {
		message.NoiseReduction = "default"
	}

	addSlider := func(slider int, targets []string) {
		message.Sliders[slider] = sliderSettings{
			Targets:   append([]string{}, targets...),
			Name:      cc.SliderNames[slider],
			Color:     cc.SliderColors[slider],
			Alignment: cc.SliderAlignment[slider],
		}
	}

	for _, names := range []map[int]string{cc.SliderNames, cc.SliderColors} {
		for slider := range names {
			addSlider(slider, nil)
		}
	}
	for slider := range cc.SliderAlignment {
		addSlider(slider, nil)
	}
	cc.SliderMapping.iterate(addSlider)

	return message
}
