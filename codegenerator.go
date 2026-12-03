package codegenerator

import (
	"bufio"
	"bytes"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"

	"gopkg.in/yaml.v2"
	"maps"
)

// var inlineTemplateRegex = regexp.MustCompile(`inline template: data file:`)
var inlineTemplateRegex = regexp.MustCompile(`\/\/ inline template: data file: "(.*)" *\r?\n((.|[\r\n])*?)\/\/ inline template end *\r?\n`)
var fileTemplateRegex = regexp.MustCompile(`\/\/ file template: data file: "(.*)" template file: "(.*)" *\r?\n`)
var globalDataRegex = regexp.MustCompile(`(\/\/|#) global data file: "(.*)" *\r?\n`)
var inlineDataRegex = regexp.MustCompile(`# inline data for template: template file: "(.*)" *\r?\n`)

// forEachDataFileRegex matches the per-data-file output directive:
//
//	// for each data file: "<glob>" output file: "<go-template path>"
//
// It is recognised only in the file passed to SingleFile. The glob is relative to the
// current working directory. For every yaml file matched, the output path is rendered as a
// Go template (with AuxilirayFunctions) against that yaml's own data, relative to the cwd,
// and the rest of the file (the directive line removed) is processed with every literal
// "{{data file}}" replaced by that yaml's path. A rendered path that is blank after
// trimming whitespace skips that yaml. The default output (the file name minus its
// extension) is not written when the directive is present.
var forEachDataFileRegex = regexp.MustCompile(`\/\/ for each data file: "(.*)" output file: "(.*)" *\r?\n`)

const dataFilePlaceholder = "{{data file}}"

func ScanFolder(rootFolder string, extension string) error {
	return filepath.WalkDir(rootFolder, func(filename string, d os.DirEntry, err error) error {
		base := filepath.Base(filename)
		if base == "node_modules" || base == ".git" {
			return filepath.SkipDir
		}
		if strings.HasSuffix(filename, extension) {
			target := filename[:len(filename)-len(extension)]
			log.Println("Generating ", target)
			return SingleFile(filename, target)
		}
		return nil
	})
}

func SingleFile(inFilename string, outFilename string) error {
	contentsBytes, err := os.ReadFile(inFilename)
	if err != nil {
		return err
	}
	match := forEachDataFileRegex.FindSubmatchIndex(contentsBytes)
	if len(match) == 0 {
		contentsBytes, err = processContents(inFilename, contentsBytes)
		if err != nil {
			return err
		}
		return writeOutput(outFilename, contentsBytes)
	}
	globExpression := string(contentsBytes[match[2]:match[3]])
	outputPathTemplate := string(contentsBytes[match[4]:match[5]])
	body := append(append([]byte{}, contentsBytes[:match[0]]...), contentsBytes[match[1]:]...)
	dataFilenames, err := filepath.Glob(globExpression)
	if err != nil {
		log.Printf("While attempting to glob expression %s out of %s at position %d", globExpression, inFilename, match[0])
		return err
	}
	parsedPath, err := template.New(fmt.Sprintf("%s:%d", inFilename, match[0])).Funcs(AuxilirayFunctions()).Parse(outputPathTemplate)
	if err != nil {
		log.Printf("While attempting to parse output file %s out of %s at position %d", outputPathTemplate, inFilename, match[0])
		return err
	}
	for _, dataFilename := range dataFilenames {
		dataContents, err := os.ReadFile(dataFilename)
		if err != nil {
			return err
		}
		var data map[any]interface{}
		err = yaml.Unmarshal(dataContents, &data)
		if err != nil {
			return err
		}
		pathBuffer := bytes.Buffer{}
		err = parsedPath.Execute(&pathBuffer, data)
		if err != nil {
			return err
		}
		target := strings.TrimSpace(pathBuffer.String())
		if target == "" {
			log.Println("Skipping data file", dataFilename, "(blank output file)")
			continue
		}
		log.Println("Generating ", target, " from data file ", dataFilename)
		// Fresh copy per data file: the processing loops write into the backing array.
		fresh := bytes.ReplaceAll(body, []byte(dataFilePlaceholder), []byte(dataFilename))
		fresh, err = processContents(inFilename, fresh)
		if err != nil {
			return err
		}
		err = writeOutput(target, fresh)
		if err != nil {
			return err
		}
	}
	return nil
}

func processContents(inFilename string, contentsBytes []byte) ([]byte, error) {
	globalData := make(map[any]any)
	for {
		match := globalDataRegex.FindSubmatchIndex(contentsBytes)
		if len(match) == 0 {
			break
		}
		upToCommand := contentsBytes[:match[0]]
		afterCommand := contentsBytes[match[1]:]
		contentsBytes = append(upToCommand, afterCommand...)

		dataFilenameGlobExpression := string(contentsBytes[match[4]:match[5]])
		dataFilenames, err := filepath.Glob(dataFilenameGlobExpression)
		if err != nil {
			log.Printf("While attempting to glob expression %s out of %s at position %d", dataFilenameGlobExpression, inFilename, match[0])
			return nil, err
		}

		for _, dataFilename := range dataFilenames {
			log.Println("Reading global data file", dataFilename)
			dataContents, err := os.ReadFile(dataFilename)
			if err != nil {
				return nil, err
			}
			var data map[any]interface{}
			err = yaml.Unmarshal(dataContents, &data)
			if err != nil {
				return nil, err
			}
			maps.Copy(globalData, data)
		}
	}
	for {
		match := fileTemplateRegex.FindSubmatchIndex(contentsBytes)
		if len(match) == 0 {
			break
		}
		dataFilenameGlobExpression := string(contentsBytes[match[2]:match[3]])
		dataFilenames, err := filepath.Glob(dataFilenameGlobExpression)
		if err != nil {
			log.Printf("While attempting to glob expression %s out of %s at position %d", dataFilenameGlobExpression, inFilename, match[0])
			return nil, err
		}
		templateFilename := string(contentsBytes[match[4]:match[5]])
		templateContents, err := os.ReadFile(templateFilename)
		if err != nil {
			log.Printf("While attempting to read template %s out of %s at position %d, template contents %s", templateFilename, inFilename, match[0], templateContents)
			return nil, err
		}
		parsedTemplate, err := template.New(fmt.Sprintf("%s:%d", inFilename, match[0])).Funcs(AuxilirayFunctions()).Parse(string(templateContents))
		if err != nil {
			log.Printf("While attempting to parse %s at position %d, template contents %s", inFilename, match[0], templateContents)
			return nil, err
		}
		outputBuffer := bytes.Buffer{}
		outputWriter := bufio.NewWriter(&outputBuffer)
		for _, dataFilename := range dataFilenames {
			log.Println("Generating using data file", dataFilename)
			dataContents, err := os.ReadFile(dataFilename)
			if err != nil {
				return nil, err
			}
			var data map[any]interface{}
			err = yaml.Unmarshal(dataContents, &data)
			if err != nil {
				return nil, err
			}
			finalData := map[any]interface{}{}
			maps.Copy(finalData, globalData)
			maps.Copy(finalData, data)
			err = parsedTemplate.Execute(outputWriter, finalData)
			if err != nil {
				return nil, err
			}
			outputWriter.Flush()
		}
		upToCommand := contentsBytes[:match[0]]
		afterCommand := contentsBytes[match[1]:]
		contentsBytes = append(upToCommand, append(outputBuffer.Bytes(), afterCommand...)...)
	}
	for {
		match := inlineTemplateRegex.FindSubmatchIndex(contentsBytes)
		if len(match) == 0 {
			break
		}
		dataFilename := string(contentsBytes[match[2]:match[3]])
		templateContents := string(contentsBytes[match[4]:match[5]])
		parsedTemplate, err := template.New(fmt.Sprintf("%s:%d", inFilename, match[0])).Funcs(AuxilirayFunctions()).Parse(templateContents)
		if err != nil {
			log.Printf("While attempting to parse %s at position %d, template contents %s", inFilename, match[0], templateContents)
			return nil, err
		}
		dataContents, err := os.ReadFile(dataFilename)
		if err != nil {
			return nil, err
		}
		var data map[any]interface{}
		err = yaml.Unmarshal(dataContents, &data)
		if err != nil {
			return nil, err
		}
		outputBuffer := bytes.Buffer{}
		outputWriter := bufio.NewWriter(&outputBuffer)
		finalData := map[any]interface{}{}
		maps.Copy(finalData, globalData)
		maps.Copy(finalData, data)
		err = parsedTemplate.Execute(outputWriter, finalData)
		if err != nil {
			return nil, err
		}
		outputWriter.Flush()
		upToCommand := contentsBytes[:match[0]]
		afterCommand := contentsBytes[match[1]:]
		contentsBytes = append(upToCommand, append(outputBuffer.Bytes(), afterCommand...)...)
	}
	match := inlineDataRegex.FindSubmatchIndex(contentsBytes)
	if len(match) > 0 {
		templateFilename := string(contentsBytes[match[2]:match[3]])
		templateContents, err := os.ReadFile(templateFilename)
		if err != nil {
			log.Printf("While attempting to read template2 %s out of %s at position %d, template contents %s", templateFilename, inFilename, match[0], templateContents)
			return nil, err
		}
		parsedTemplate, err := template.New(fmt.Sprintf("%s:%d", inFilename, match[0])).Funcs(AuxilirayFunctions()).Parse(string(templateContents))
		if err != nil {
			log.Printf("While attempting to parse %s at position %d, template contents %s", inFilename, match[0], templateContents)
			return nil, err
		}
		var data map[any]interface{}
		err = yaml.Unmarshal(contentsBytes, &data)
		if err != nil {
			return nil, err
		}

		outputBuffer := bytes.Buffer{}
		outputWriter := bufio.NewWriter(&outputBuffer)
		finalData := map[any]interface{}{}
		maps.Copy(finalData, globalData)
		maps.Copy(finalData, data)
		err = parsedTemplate.Execute(outputWriter, finalData)
		if err != nil {
			return nil, err
		}
		outputWriter.Flush()
		contentsBytes = outputBuffer.Bytes()
	}
	return contentsBytes, nil
}

func writeOutput(outFilename string, contentsBytes []byte) error {
	err := os.WriteFile(outFilename, contentsBytes, 0644)
	if err != nil {
		return err
	}
	if strings.HasSuffix(outFilename, ".go") {
		_, err = exec.Command("gofmt", "-w", outFilename).CombinedOutput()
		if err != nil {
			log.Println("gofmt failed:", outFilename, " error: ", err)
			return err
		}
	}
	return nil
}
