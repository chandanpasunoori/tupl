package playground

// The playground's starting points. Each must load cleanly with every
// assertion passing; the tests check it.
var samples = []Sample{
	{
		Name:  "documents",
		Title: "Documents and folders",
		Schema: `definition user {}

definition team {
	relation member: user | team#member
}

definition folder {
	relation parent: folder
	relation owner: user
	relation viewer: user | user:* | team#member
	permission view = viewer + owner + parent->view
	permission edit = owner + parent->edit
}

definition document {
	relation parent: folder
	relation owner: user
	relation editor: user | team#member
	relation viewer: user | team#member
	relation banned: user
	permission edit = owner + editor + parent->edit
	permission view = (viewer + edit + parent->view) - banned
}
`,
		Relationships: `// The engineering team can see the docs folder.
team:eng#member@user:alice
team:eng#member@user:dave
folder:docs#viewer@team:eng#member
folder:docs#owner@user:carol

// The readme lives in docs; dave is banned from it.
document:readme#parent@folder:docs
document:readme#editor@user:bob
document:readme#banned@user:dave

// Anyone can see the public folder.
folder:public#viewer@user:*
document:faq#parent@folder:public`,
		Assertions: `allowed document:readme#view@user:alice
allowed document:readme#edit@user:bob
allowed document:readme#edit@user:carol
denied document:readme#edit@user:alice
denied document:readme#view@user:dave
allowed document:faq#view@user:eve`,
		Resource: "document:readme", Permission: "view", Subject: "user:alice",
	},
	{
		Name:  "repositories",
		Title: "Organizations, teams and repositories",
		Schema: `definition user {}

definition organization {
	relation admin: user
	relation member: user
	permission manage = admin
	permission belong = admin + member
}

definition team {
	relation maintainer: user
	relation member: user | team#members
	permission members = maintainer + member
}

definition repository {
	relation owner: organization
	relation admin: user | team#members
	relation writer: user | team#members
	relation reader: user | team#members
	permission push = admin + writer + owner->manage
	permission pull = push + reader + owner->belong
}
`,
		Relationships: `organization:acme#admin@user:ada
organization:acme#member@user:bo
team:core#maintainer@user:cy
team:core#member@user:dee

repository:engine#owner@organization:acme
repository:engine#writer@team:core#members

// An outside contributor can read the docs, and nothing else.
repository:docs#owner@organization:acme
repository:docs#reader@user:eve`,
		Assertions: `allowed repository:engine#push@user:ada
allowed repository:engine#push@user:dee
allowed repository:engine#pull@user:bo
denied repository:engine#push@user:bo
denied repository:engine#pull@user:eve
allowed repository:docs#pull@user:eve`,
		Resource: "repository:engine", Permission: "push", Subject: "user:dee",
	},
	{
		Name:  "workspaces",
		Title: "Multi-tenant workspaces",
		Schema: `definition user {}

// Nobody outside a tenant, or suspended in it, gets in.
definition tenant {
	relation admin: user
	relation member: user
	relation guest: user
	relation suspended: user
	permission administer = admin
	permission enter = (admin + member + guest) - suspended
}

definition workspace {
	relation tenant: tenant
	relation owner: user
	relation member: user
	relation guest: user
	permission manage = owner + tenant->administer
	permission edit = (manage + member) & tenant->enter
	permission view = (edit + guest) & tenant->enter
}

definition project {
	relation workspace: workspace
	relation lead: user
	permission edit = lead + workspace->edit
	permission view = edit + workspace->view
}
`,
		Relationships: `tenant:acme#admin@user:ann
tenant:acme#member@user:ben
tenant:acme#member@user:cid
tenant:acme#suspended@user:cid
tenant:globex#member@user:gus

workspace:design#tenant@tenant:acme
workspace:design#member@user:ben
workspace:design#member@user:cid
// gus belongs to another tenant, so the guest grant gives him nothing.
workspace:design#guest@user:gus

project:launch#workspace@workspace:design`,
		Assertions: `allowed project:launch#edit@user:ann
allowed project:launch#view@user:ben
denied project:launch#edit@user:cid
denied project:launch#view@user:cid
denied workspace:design#view@user:gus`,
		Resource: "project:launch", Permission: "view", Subject: "user:cid",
	},
	{
		Name:  "sharing",
		Title: "Sharing with groups and public links",
		Schema: `definition user {}

definition group {
	relation owner: user
	relation member: user | group#members
	permission members = owner + member
}

definition folder {
	relation parent: folder
	relation owner: user
	relation editor: user | group#members
	relation viewer: user | user:* | group#members
	permission edit = owner + editor + parent->edit
	permission view = edit + viewer + parent->view
}

definition file {
	relation parent: folder
	relation owner: user
	relation editor: user | group#members
	relation viewer: user | user:* | group#members
	permission edit = owner + editor + parent->edit
	permission view = edit + viewer + parent->view
	permission share = owner + parent->edit
}
`,
		Relationships: `group:design#owner@user:mia
group:design#member@user:noah

folder:shared#owner@user:mia
folder:shared#editor@group:design#members
folder:plans#parent@folder:shared

file:roadmap#parent@folder:plans
// A public link: anyone can view the roadmap.
file:roadmap#viewer@user:*

file:budget#parent@folder:shared
file:budget#owner@user:oli`,
		Assertions: `allowed file:roadmap#edit@user:noah
allowed file:roadmap#view@user:zed
denied file:budget#view@user:zed
allowed file:budget#share@user:oli
allowed file:budget#share@user:mia
denied file:roadmap#share@user:zed`,
		Resource: "file:roadmap", Permission: "edit", Subject: "user:noah",
	},
	{
		Name:  "expiring",
		Title: "Access that expires",
		Schema: `use expiration

definition user {}

definition team {
	relation member: user | user with expiration
}

definition project {
	relation owner: user
	relation member: user | user with expiration | team#member
	relation suspended: user with expiration
	permission edit = owner + member
	permission view = edit - suspended
}
`,
		Relationships: `project:apollo#owner@user:ada
// A contractor, until the end of June.
project:apollo#member@user:cy[expiration:2026-07-01T00:00:00Z]
// On trial in the core team until mid-June.
team:core#member@user:dee[expiration:2026-06-15T00:00:00Z]
project:apollo#member@team:core#member
// Suspended for a week: the owner can't view, though she still edits.
project:apollo#suspended@user:ada[expiration:2026-06-08T00:00:00Z]`,
		Assertions: `allowed project:apollo#edit@user:cy
allowed project:apollo#view@user:cy
allowed project:apollo#view@user:dee
allowed project:apollo#edit@user:ada
denied project:apollo#view@user:ada
denied project:apollo#view@user:zed`,
		Resource: "project:apollo", Permission: "view", Subject: "user:ada",
		Now: "2026-06-05T00:00:00Z",
	},
	{
		Name:  "network",
		Title: "Access by network",
		Schema: `// Holds when the request comes from the network the relationship names.
caveat on_network(user_ip ipaddress, allowed_cidr string) {
	user_ip.in_cidr(allowed_cidr)
}

definition user {}

definition document {
	relation owner: user
	relation viewer: user | user with on_network
	permission view = owner + viewer
}
`,
		Relationships: `document:plan#owner@user:ada
// Contractors, from the office network only.
document:plan#viewer@user:cy[on_network:{"allowed_cidr":"10.0.0.0/8"}]
document:plan#viewer@user:dee[on_network:{"allowed_cidr":"192.168.1.0/24"}]`,
		Assertions: `allowed document:plan#view@user:ada
allowed document:plan#view@user:cy with {"user_ip": "10.1.2.3"}
denied document:plan#view@user:cy with {"user_ip": "172.16.0.1"}
// Without the request's address, the caveat can't decide.
conditional document:plan#view@user:dee
denied document:plan#view@user:zed`,
		Resource: "document:plan", Permission: "view", Subject: "user:cy",
		Context: `{"user_ip": "10.1.2.3"}`,
	},
}
