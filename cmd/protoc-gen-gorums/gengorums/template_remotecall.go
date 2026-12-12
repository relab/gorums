package gengorums

var remoteCallComment = `
{{- if .Decl}}
{{$comments := .Method.Comments.Leading}}
{{if ne $comments ""}}
{{$comments -}}
//
{{end -}}
// {{$method}} is a remote call on the client's node.
//
// Example:
//
//	resp, err := nodeClient.{{$method}}(ctx, in)
{{end -}}
`

var remoteCallVar = `
{{$genFile := .GenFile}}
{{$rpc := use "gorumsimpl.RemoteCall" .GenFile}}
{{$impl := .Impl}}
{{$local := localNames "c ctx in" $in $out $context $rpc}}
`

var remoteCallSignature = `{{if not .Decl}}func ({{$local.c}} {{$impl}}) {{end}}{{$method}}(` +
	`{{$local.ctx}} {{$context}}, {{$local.in}} *{{$in}})` +
	` (*{{$out}}, error)`

var remoteCallBody = `{{if not .Decl}} {
	return {{$rpc}}[*{{$in}}, *{{$out}}]({{$local.ctx}}, {{$local.c}}.node, {{$local.in}}, "{{$fullName}}")
}
{{end}}`

var remoteCall = commonVariables +
	remoteCallVar +
	remoteCallComment +
	remoteCallSignature +
	remoteCallBody
