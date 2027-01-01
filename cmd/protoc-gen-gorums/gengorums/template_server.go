package gengorums

import "google.golang.org/protobuf/compiler/protogen"

// serverNames holds the package-level identifiers that [genServer] declares
// for a service. The server templates take them as data, so that the templates
// and [serviceIdents] agree on the names.
type serverNames struct {
	// Interface is the name of the server interface.
	Interface string
	// Register is the name of the function that registers an implementation.
	Register string
	// Unimplemented is the name of the type that an implementation can embed.
	Unimplemented string
}

// serverNamesOf returns the identifiers that [genServer] declares for the
// given service.
func serverNamesOf(service *protogen.Service) serverNames {
	name := service.GoName + serverSuffix
	return serverNames{
		Interface:     name,
		Register:      registerPrefix + name,
		Unimplemented: unimplementedPrefix + name,
	}
}

// idents returns the names as a list.
func (n serverNames) idents() []string {
	return []string{n.Interface, n.Register, n.Unimplemented}
}

// genServer generates the server interface, unimplemented server type, and
// registration function of each service.
func genServer(g *protogen.GeneratedFile, services []*protogen.Service) {
	// serverService is a service with the names that the server templates
	// declare for it.
	type serverService struct {
		Service *protogen.Service
		Names   serverNames
	}
	// serverData is the data of the server template.
	type serverData struct {
		GenFile  *protogen.GeneratedFile
		Services []serverService
	}
	data := serverData{GenFile: g}
	for _, service := range services {
		data.Services = append(data.Services, serverService{service, serverNamesOf(service)})
	}
	g.P(mustExecute(parseTemplate("server", server), data))
}

var serverVariables = `
{{$context := use "gorums.ServerContext" .GenFile}}
`

var serverInterface = `
{{$genFile := .GenFile}}
{{range .Services -}}
{{$service := .Service.GoName}}
{{$serviceComments := .Service.Comments.Leading}}
// {{.Names.Interface}} is the server API for {{$service}}.
{{if ne $serviceComments ""}}//
{{$serviceComments}}{{end}}type {{.Names.Interface}} interface {
	{{- range .Service.Methods}}
	{{- if isOneway .}}
	{{.GoName}}({{$context}}, *{{in $genFile .}})
	{{- else if isStreamingServer .}}
	{{.GoName}}({{$context}}, *{{in $genFile .}}, func(*{{out $genFile .}}))
	{{- else}}
	{{.GoName}}({{$context}}, *{{in $genFile .}}) (*{{out $genFile .}}, error)
	{{- end}}
	{{- end}}
}
{{- end}}
`

var unimplementedServer = `
{{$genFile := .GenFile}}
{{$setHandlerError := use "gorumsimpl.SetHandlerError" $genFile}}
{{$statusError := use "status.Error" $genFile}}
{{$unimplemented := use "codes.Unimplemented" $genFile}}
{{range .Services -}}
{{$names := .Names}}
// {{$names.Unimplemented}} implements each method of {{$names.Interface}}
// with an error of code Unimplemented. An implementation that embeds
// {{$names.Unimplemented}} by value still implements {{$names.Interface}}
// after the service gains a method.
//
// An inherited method replies to the caller with the error. For a one-way
// method, the client records the reply in [gorums.Node.UnmatchedErrors].
type {{$names.Unimplemented}} struct{}
{{range .Service.Methods}}
{{- if isOneway .}}
func ({{$names.Unimplemented}}) {{.GoName}}(ctx {{$context}}, _ *{{in $genFile .}}) {
	{{$setHandlerError}}(ctx, {{$statusError}}({{$unimplemented}}, "method {{.Desc.FullName}} not implemented"))
}
{{- else if isStreamingServer .}}
func ({{$names.Unimplemented}}) {{.GoName}}(ctx {{$context}}, _ *{{in $genFile .}}, _ func(*{{out $genFile .}})) {
	{{$setHandlerError}}(ctx, {{$statusError}}({{$unimplemented}}, "method {{.Desc.FullName}} not implemented"))
}
{{- else}}
func ({{$names.Unimplemented}}) {{.GoName}}({{$context}}, *{{in $genFile .}}) (*{{out $genFile .}}, error) {
	return nil, {{$statusError}}({{$unimplemented}}, "method {{.Desc.FullName}} not implemented")
}
{{- end}}
{{end}}
{{- end}}
`

var registerInterface = `
{{$genFile := .GenFile}}
{{$gorumsMessage := use "gorums.Message" .GenFile}}
{{$protoMessage := use "proto.Message" .GenFile}}
{{$registrar := use "gorums.ServiceRegistrar" $genFile}}
{{range .Services -}}
{{$names := .Names}}
{{$reg := localNames "srv impl" $context $gorumsMessage $protoMessage (methodTypes $genFile .Service)}}

func {{$names.Register}}({{$reg.srv}} {{$registrar}}, {{$reg.impl}} {{$names.Interface}}) {
	{{- range .Service.Methods}}
	{{- $local := localNames "ctx in req resp send err" $context $gorumsMessage $protoMessage (in $genFile .) (out $genFile .) $reg.impl}}
	{{$reg.srv}}.RegisterHandler("{{.Desc.FullName}}", func({{$local.ctx}} {{$context}}, {{$local.in}} *{{$gorumsMessage}}, {{if isOneway .}}_{{else}}{{$local.send}}{{end}} func({{$protoMessage}})) error {
		{{$local.req}} := {{$local.in}}.As[*{{in $genFile .}}]()
		{{- if isOneway .}}
		{{$reg.impl}}.{{.GoName}}({{$local.ctx}}, {{$local.req}})
		{{- else if isStreamingServer .}}
		{{$reg.impl}}.{{.GoName}}({{$local.ctx}}, {{$local.req}}, func({{$local.resp}} *{{out $genFile .}}) {
			{{$local.send}}({{$local.resp}})
		})
		{{- else }}
		{{$local.resp}}, {{$local.err}} := {{$reg.impl}}.{{.GoName}}({{$local.ctx}}, {{$local.req}})
		if {{$local.err}} != nil {
			return {{$local.err}}
		}
		{{$local.send}}({{$local.resp}})
		{{- end}}
		return nil
	})
	{{- end}}
}
{{- end}}
`

var server = serverVariables + serverInterface + unimplementedServer + registerInterface
