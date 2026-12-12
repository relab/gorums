package gengorums

var mcVar = `
{{$genFile := .GenFile}}
{{$multicast := use "gorumsimpl.Multicast" .GenFile}}
{{$multicastScatter := use "gorumsimpl.MulticastScatter" .GenFile}}
{{$errScatterCount := use "gorums.ErrScatterCount" .GenFile}}
{{$onewayCall := use "gorums.OnewayCall" .GenFile}}
{{$impl := .Impl}}
{{$scatterName := scatterName .Method}}
{{$local := localNames "c ctx in" $in $context $multicast $multicastScatter}}
`

var multicastComment = `
{{- if .Decl}}
{{$comments := .Method.Comments.Leading}}
{{if ne $comments ""}}
{{$comments -}}
{{else}}
// {{$method}} returns a one-way call handle for the client's configuration.
// The call has no application reply.
{{- if isScatter .Method}}
// Use {{$scatterName}} to send a different message to each node.
{{- end}}
//
// To dispatch the call, use Send or Async. If a destination rejects the call,
// Gorums continues with the remaining destinations. Send reports errors up to
// and including queue admission. Async returns a handle whose Wait method
// reports any errors from queue admission or from writing queued calls to the
// local stream.
{{end -}}
//
// Example:
//
//	err := client.{{$method}}(ctx, in).Send()
//
// To wait for dispatch to finish:
//
//	h := client.{{$method}}(ctx, in).Async()
//	err = h.Wait()
{{end -}}
`

var multicastSignature = `{{if not .Decl}}func ({{$local.c}} {{$impl}}) {{end}}{{$method}}(` +
	`{{$local.ctx}} {{$context}}, {{$local.in}} *{{$in}})` +
	` *{{$onewayCall}}[*{{$in}}]`

var multicastBody = `{{if not .Decl}} {
	return {{$multicast}}({{$local.ctx}}, {{$local.c}}.config, {{$local.in}}, "{{$fullName}}")
}
{{end}}`

var multicastScatterSignature = `{{if not .Decl}}func ({{$local.c}} {{$impl}}) {{end}}{{$scatterName}}(` +
	`{{$local.ctx}} {{$context}}, {{$local.in}} []*{{$in}})` +
	` *{{$onewayCall}}[*{{$in}}]`

var multicastScatterBody = `{{if not .Decl}} {
	return {{$multicastScatter}}({{$local.ctx}}, {{$local.c}}.config, {{$local.in}}, "{{$fullName}}")
}
{{end}}`

// multicastScatter generates the scatter method of a multicast with the
// scatter option.
var multicastScatter = `{{if isScatter .Method}}` +
	scatterComment(`err := client.{{$scatterName}}(ctx, in).Send()`) +
	multicastScatterSignature + multicastScatterBody + `{{end}}`

var multicastCall = commonVariables +
	mcVar +
	multicastComment +
	multicastSignature +
	multicastBody +
	multicastScatter
