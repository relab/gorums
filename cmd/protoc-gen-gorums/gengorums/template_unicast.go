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
//
{{end -}}
// {{$method}} is a unicast on the client's node.
// See [{{$onewayCall}}] for dispatch and errors.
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
