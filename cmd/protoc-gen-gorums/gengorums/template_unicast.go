package gengorums

var unicastVar = `
{{$genFile := .GenFile}}
{{$unicast := use "gorumsimpl.Unicast" .GenFile}}
{{$onewayCall := use "gorums.OnewayCall" .GenFile}}
{{$impl := .Impl}}
{{$local := localNames "c ctx in" $in $context $unicast}}
`

var unicastComment = `
{{- if .Decl}}
{{$comments := .Method.Comments.Leading}}
{{if ne $comments ""}}
{{$comments -}}
{{else}}
// {{$method}} returns a one-way call handle for the client's node.
// The call has no application reply.
//
// To dispatch the call, use Send or Async. Send reports errors up to and
// including queue admission. Async returns a handle whose Wait method reports
// any error from queue admission or from writing the queued call to the local
// stream.
{{end -}}
//
// Example:
//
//	err := nodeClient.{{$method}}(ctx, in).Send()
//
// To wait for dispatch to finish:
//
//	h := nodeClient.{{$method}}(ctx, in).Async()
//	err = h.Wait()
{{end -}}
`

var unicastSignature = `{{if not .Decl}}func ({{$local.c}} {{$impl}}) {{end}}{{$method}}(` +
	`{{$local.ctx}} {{$context}}, {{$local.in}} *{{$in}})` +
	` *{{$onewayCall}}[*{{$in}}]`

var unicastBody = `{{if not .Decl}} {
	return {{$unicast}}({{$local.ctx}}, {{$local.c}}.node, {{$local.in}}, "{{$fullName}}")
}
{{end}}`

var unicastCall = commonVariables +
	unicastVar +
	unicastComment +
	unicastSignature +
	unicastBody
