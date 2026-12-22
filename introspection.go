package graphql

import (
	"context"
	"fmt"
	"net/http"

	"github.com/pkg/errors"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
)

// IntrospectOptions represents the options for the IntrospectAPI function
type IntrospectOptions struct {
	// mergeFunc is an option-specific merger. This makes adding new options easier.
	// If non-nil (i.e. created by an introspection func here), then sets its own options into opts.
	mergeFunc func(opts *IntrospectOptions)

	client  *http.Client
	ctx     context.Context
	retrier Retrier
	wares   []NetworkMiddleware
}

// Context returns either a given context or an instance of the context.Background
func (o *IntrospectOptions) Context() context.Context {
	if o.ctx == nil {
		return context.Background()
	}
	return o.ctx
}

// Apply applies the options to a given queryer
func (o *IntrospectOptions) Apply(queryer Queryer) Queryer {
	if q, ok := queryer.(QueryerWithMiddlewares); ok && len(o.wares) > 0 {
		queryer = q.WithMiddlewares(o.wares)
	}
	if q, ok := queryer.(HTTPQueryer); ok && o.client != nil {
		queryer = q.WithHTTPClient(o.client)
	}
	return queryer
}

func mergeIntrospectOptions(opts ...*IntrospectOptions) *IntrospectOptions {
	res := &IntrospectOptions{}
	for _, opt := range opts {
		if opt.mergeFunc != nil { // Verify non-nil. Previously did not require mergeFuncs. so could panic if client code uses raw "&IntrospectOptions{}".
			opt.mergeFunc(res)
		}
	}
	return res
}

// IntrospectWithMiddlewares returns an instance of graphql.IntrospectOptions with given middlewares
// to be pass to an instance of a graphql.Queryer by the IntrospectOptions.Apply function
func IntrospectWithMiddlewares(wares ...NetworkMiddleware) *IntrospectOptions {
	return introspectOptsFunc(func(opts *IntrospectOptions) {
		opts.wares = append(opts.wares, wares...)
	})
}

// IntrospectWithHTTPClient returns an instance of graphql.IntrospectOptions with given client
// to be pass to an instance of a graphql.Queryer by the IntrospectOptions.Apply function
func IntrospectWithHTTPClient(client *http.Client) *IntrospectOptions {
	return introspectOptsFunc(func(opts *IntrospectOptions) {
		opts.client = client
	})
}

func introspectOptsFunc(fn func(opts *IntrospectOptions)) *IntrospectOptions {
	opts := &IntrospectOptions{mergeFunc: fn}
	opts.mergeFunc(opts)
	return opts
}

// IntrospectWithHTTPClient returns an instance of graphql.IntrospectOptions with given context
// to be used as a parameter for graphql.Queryer.Query function in the graphql.IntrospectAPI function
func IntrospectWithContext(ctx context.Context) *IntrospectOptions {
	return introspectOptsFunc(func(opts *IntrospectOptions) {
		opts.ctx = ctx
	})
}

// IntrospectWithRetrier returns an instance of graphql.IntrospectOptions with the given Retrier.
// For a fixed number of retries, see CountRetrier.
func IntrospectWithRetrier(retrier Retrier) *IntrospectOptions {
	return introspectOptsFunc(func(opts *IntrospectOptions) {
		opts.retrier = retrier
	})
}

// IntrospectRemoteSchema is used to build a RemoteSchema by firing the introspection query
// at a remote service and reconstructing the schema object from the response
func IntrospectRemoteSchema(url string, opts ...*IntrospectOptions) (*RemoteSchema, error) {
	// introspect the schema at the designated url
	schema, err := IntrospectAPI(NewSingleRequestQueryer(url), opts...)
	if err != nil {
		return nil, err
	}

	return &RemoteSchema{
		URL:    url,
		Schema: schema,
	}, nil
}

// IntrospectRemoteSchemas takes a list of URLs and creates a RemoteSchema by invoking
// graphql.IntrospectRemoteSchema at that location.
func IntrospectRemoteSchemas(urls ...string) ([]*RemoteSchema, error) {
	return IntrospectRemoteSchemasWithOptions(urls)
}

// IntrospectRemoteSchemasWithOptions takes a list of URLs and an optional list of graphql.IntrospectionOptions
// and creates a RemoteSchema by invoking graphql.IntrospectRemoteSchema at that location.
func IntrospectRemoteSchemasWithOptions(urls []string, opts ...*IntrospectOptions) ([]*RemoteSchema, error) {
	// build up the list of remote schemas
	schemas := []*RemoteSchema{}

	for _, service := range urls {
		// introspect the locations
		schema, err := IntrospectRemoteSchema(service, opts...)
		if err != nil {
			return nil, err
		}

		// add the schema to the list
		schemas = append(schemas, schema)
	}

	return schemas, nil
}

// IntrospectAPI send the introspection query to a Queryer and builds up the
// schema object described by the result
func IntrospectAPI(queryer Queryer, opts ...*IntrospectOptions) (*ast.Schema, error) {
	// apply the options to the given queryer
	opt := mergeIntrospectOptions(opts...)
	queryer = opt.Apply(queryer)

	withRetries := func(attempt func() error) error {
		err := attempt()
		if opt.retrier != nil {
			// if available, retry on failures
			var attempts uint = 1
			for err != nil && opt.retrier.ShouldRetry(err, attempts) {
				err = attempt()
				attempts++
			}
		}
		return err
	}

	// ask the service what it can list before asking for it: a service that rejects or
	// fails the introspection query must never get a query that asks for less instead
	var capabilities introspectionCapabilitiesResult
	err := withRetries(func() error {
		capabilities = introspectionCapabilitiesResult{}
		input := &QueryInput{
			Query:         introspectionCapabilitiesQuery,
			OperationName: "IntrospectionCapabilities",
		}
		return errors.WithMessage(queryer.Query(opt.Context(), input, &capabilities), "capabilities query failed")
	})
	if err != nil {
		return nil, err
	}
	introspectionQuery := IntrospectionQuery
	if capabilities.listsDeprecatedInputValues() {
		introspectionQuery = introspectionQueryWithDeprecatedInputValues
	}

	// fire the introspection query
	var result IntrospectionQueryResult
	err = withRetries(func() error {
		result = IntrospectionQueryResult{}
		input := &QueryInput{
			Query:         introspectionQuery,
			OperationName: "IntrospectionQuery",
		}
		return errors.WithMessage(queryer.Query(opt.Context(), input, &result), "query failed")
	})
	if err != nil {
		return nil, err
	}

	// grab the schema
	remoteSchema := result.Schema

	// create a schema we will build up over time
	schema := &ast.Schema{
		Types:         map[string]*ast.Definition{},
		Directives:    map[string]*ast.DirectiveDefinition{},
		PossibleTypes: map[string][]*ast.Definition{},
		Implements:    map[string][]*ast.Definition{},
	}

	// if we dont have a name on the response
	if remoteSchema == nil || remoteSchema.QueryType.Name == "" {
		return nil, errors.New("Could not find the root query")
	}

	// add each directive to the schema
	for _, directive := range remoteSchema.Directives {
		// if we dont have a name
		if directive.Name == "" {
			return nil, errors.New("could not find directive name")
		}

		// the list of directive locations
		locations, err := introspectionUnmarshalDirectiveLocation(directive.Locations)
		if err != nil {
			return nil, err
		}

		// save the directive definition to the schema
		args, err := introspectionConvertArgList(directive.Args)
		if err != nil {
			return nil, err
		}
		schema.Directives[directive.Name] = &ast.DirectiveDefinition{
			Position: &ast.Position{
				Src: &ast.Source{
					BuiltIn: isBuiltInDirective(directive.Name),
				},
			},
			Name:        directive.Name,
			Description: directive.Description,
			Arguments:   args,
			Locations:   locations,
		}
	}

	// the types below point their deprecated fields and enum values at this definition,
	// or at the built-in one for a service that does not list the directive
	deprecated := schema.Directives["deprecated"]
	if deprecated == nil {
		deprecated = builtInDeprecatedDirective
	}

	// reconstructing the schema happens in a few pass throughs
	// the first builds a map of type names to their definition
	// the second pass goes over the definitions and reconstructs the types

	// add each type to the schema
	for _, remoteType := range remoteSchema.Types {
		// convert turn the API payload into a schema type
		schemaType := introspectionUnmarshalType(remoteType, deprecated)

		// check if this type is the QueryType
		if remoteType.Name == remoteSchema.QueryType.Name {
			schema.Query = schemaType
		} else if remoteSchema.MutationType != nil && schemaType.Name == remoteSchema.MutationType.Name {
			schema.Mutation = schemaType
		} else if remoteSchema.SubscriptionType != nil && schemaType.Name == remoteSchema.SubscriptionType.Name {
			schema.Subscription = schemaType
		}

		// register the type with the schema
		schema.Types[schemaType.Name] = schemaType
	}

	// the second pass constructs the fields and
	for _, remoteType := range remoteSchema.Types {
		// a reference to the type
		storedType, ok := schema.Types[remoteType.Name]
		if !ok {
			return nil, err
		}

		// make sure we record that a type implements itself
		schema.AddImplements(remoteType.Name, storedType)
		if storedType.Kind == ast.Object {
			addPossibleTypeOnce(schema, remoteType.Name, storedType) // When evaluating matching fragments, Objects count as a possible type for themselves.
		}

		// if we are looking at an enum
		if len(remoteType.PossibleTypes) > 0 {
			// build up an empty list of union types
			storedType.Types = []string{}

			// each union value needs to be added to the list
			for _, possibleType := range remoteType.PossibleTypes {
				// if there is no name
				if possibleType.Name == "" {
					return nil, errors.New("Could not find name of type")
				}

				possibleTypeDef, ok := schema.Types[possibleType.Name]
				if !ok {
					return nil, errors.New("Could not find type definition for union implementation")
				}

				// skip the type, if the name equals the current one
				if possibleType.Name == storedType.Name {
					continue
				}
				if storedType.Kind == ast.Union {
					storedType.Types = append(storedType.Types, possibleType.Name)
				}

				// add the possible type to the schema
				addPossibleTypeOnce(schema, remoteType.Name, possibleTypeDef)
				schema.AddImplements(possibleType.Name, storedType)
			}
		}

		if len(remoteType.Interfaces) > 0 {
			// each interface value needs to be added to the list
			for _, iFace := range remoteType.Interfaces {
				// if there is no name
				if iFace.Name == "" {
					return nil, errors.New("Could not find name of type")
				}

				// add the type to the union definition
				storedType.Interfaces = append(storedType.Interfaces, iFace.Name)

				iFaceDef, ok := schema.Types[iFace.Name]
				if !ok {
					return nil, errors.New("Could not find type definition for union implementation")
				}

				// add the possible type to the schema
				addPossibleTypeOnce(schema, iFaceDef.Name, storedType)
				schema.AddImplements(storedType.Name, iFaceDef)
			}
		}

		// build up a list of fields associated with the type
		fields := ast.FieldList{}

		for _, field := range remoteType.Fields {
			// add the field to the list
			args, err := introspectionConvertArgList(field.Args)
			if err != nil {
				return nil, err
			}
			fields = append(fields, &ast.FieldDefinition{
				Name:        field.Name,
				Type:        introspectionUnmarshalTypeRef(&field.Type),
				Description: field.Description,
				Arguments:   args,
				Directives:  introspectionDeprecatedDirectives(deprecated, field.IsDeprecated, field.DeprecationReason),
			})
		}

		for _, field := range remoteType.InputFields {
			// add the field to the list
			fields = append(fields, &ast.FieldDefinition{
				Name:        field.Name,
				Type:        introspectionUnmarshalTypeRef(&field.Type),
				Description: field.Description,
			})
		}

		// save the list of fields in the schema type
		storedType.Fields = fields
	}

	// we're done here
	return schema, nil
}

func addPossibleTypeOnce(schema *ast.Schema, name string, definition *ast.Definition) {
	for _, typ := range schema.PossibleTypes[name] {
		if typ.Name == definition.Name {
			return
		}
	}
	schema.AddPossibleType(name, definition)
}

func introspectionConvertArgList(args []IntrospectionInputValue) (ast.ArgumentDefinitionList, error) {
	result := ast.ArgumentDefinitionList{}

	// we need to add each argument to the field
	for _, argument := range args {
		defaultValue, err := introspectionUnmarshalArgumentDefaultValue(argument)
		if err != nil {
			return nil, err
		}
		result = append(result, &ast.ArgumentDefinition{
			Name:         argument.Name,
			Description:  argument.Description,
			Type:         introspectionUnmarshalTypeRef(&argument.Type),
			DefaultValue: defaultValue,
		})
	}

	return result, nil
}

func introspectionUnmarshalType(schemaType IntrospectionQueryFullType, deprecated *ast.DirectiveDefinition) *ast.Definition {
	definition := &ast.Definition{
		Name:        schemaType.Name,
		Description: schemaType.Description,
		BuiltIn:     isBuiltInType(schemaType.Name),
	}

	// the kind of type
	switch schemaType.Kind {
	case "OBJECT":
		definition.Kind = ast.Object
	case "SCALAR":
		definition.Kind = ast.Scalar
	case "INTERFACE":
		definition.Kind = ast.Interface
	case "UNION":
		definition.Kind = ast.Union
	case "INPUT_OBJECT":
		definition.Kind = ast.InputObject
	case "ENUM":
		definition.Kind = ast.Enum
		// save the enum values
		definition.EnumValues = ast.EnumValueList{}

		// convert each enum value into the appropriate object
		for _, value := range schemaType.EnumValues {
			definition.EnumValues = append(definition.EnumValues, &ast.EnumValueDefinition{
				Name:        value.Name,
				Description: value.Description,
				Directives:  introspectionDeprecatedDirectives(deprecated, value.IsDeprecated, value.DeprecationReason),
			})
		}
	}
	return definition
}

// builtInDeprecatedDirective is @deprecated as the October 2021 GraphQL specification defines it, for
// a service that reports deprecations without listing the directive. It is spelled out here because
// gqlparser's prelude definition carries the whole prelude source in its positions, which a consumer
// that serializes a schema writes out once per deprecated element.
var builtInDeprecatedDirective = &ast.DirectiveDefinition{
	Name: "deprecated",
	Arguments: ast.ArgumentDefinitionList{{
		Name:         "reason",
		Type:         ast.NamedType("String", &ast.Position{}),
		DefaultValue: &ast.Value{Raw: "No longer supported", Kind: ast.StringValue},
	}},
	Locations: []ast.DirectiveLocation{ast.LocationFieldDefinition, ast.LocationEnumValue},
	Position:  &ast.Position{Src: &ast.Source{BuiltIn: true}},
}

// introspectionDeprecatedDirectives rebuilds the @deprecated directive behind the isDeprecated and
// deprecationReason that introspection reports for a field or an enum value.
//
// The directive carries its definition, as it does in a schema gqlparser validated: consumers that
// merge schemas read it to decide whether two @deprecated on the same element may coexist.
//
// A missing or empty reason gets the specification's default: gqlgen reports a bare @deprecated as
// null, graphql-js and graphql-php as the default, and both must merge as one directive.
func introspectionDeprecatedDirectives(definition *ast.DirectiveDefinition, isDeprecated bool, reason string) ast.DirectiveList {
	if !isDeprecated {
		return nil
	}

	if reason == "" {
		reason = builtInDeprecatedDirective.Arguments[0].DefaultValue.Raw
	}
	return ast.DirectiveList{{
		Name:       "deprecated",
		Definition: definition,
		Arguments: ast.ArgumentList{{
			Name:  "reason",
			Value: &ast.Value{Raw: reason, Kind: ast.StringValue},
		}},
	}}
}

// introspectionUnmarshalArgumentDefaultValue returns the *ast.Value form of an argument's default value.
//
// The tricky part here is the default value comes in as a string, so it's non-trivial to unmarshal.
// This takes advantage of gqlparser's loose validation when parsing an argument's default value even if the type is wrong (to avoid including full definitions of custom types).
// This validation will likely become stricter with time -- hopefully the library will provide some additional tools to parse the default value separately.
func introspectionUnmarshalArgumentDefaultValue(argument IntrospectionInputValue) (*ast.Value, error) {
	if argument.DefaultValue == "" {
		return nil, nil
	}
	const inputValueQuery = `
type Query {
	field(input: String = %s): String
}
`
	schema, err := gqlparser.LoadSchema(&ast.Source{
		Input: fmt.Sprintf(inputValueQuery, argument.DefaultValue),
	})
	if err != nil {
		return nil, err
	}
	return schema.Query.Fields.ForName("field").Arguments.ForName("input").DefaultValue, nil
}

// a mapping of marshaled directive locations to their parsed equivalent
var directiveLocationMap map[string]ast.DirectiveLocation

func introspectionUnmarshalDirectiveLocation(locs []string) ([]ast.DirectiveLocation, error) {
	result := []ast.DirectiveLocation{}

	// each location needs to be mapped over
	for _, value := range locs {
		// look up the directive location for the API response
		location, ok := directiveLocationMap[value]
		if !ok {
			return nil, fmt.Errorf("encountered unknown directive location: %s", value)
		}

		// add the result to the list
		result = append(result, location)
	}

	// we're done
	return result, nil
}

func introspectionUnmarshalTypeRef(response *IntrospectionTypeRef) *ast.Type {
	// we could have a non-null list of a field
	if response.Kind == "NON_NULL" && response.OfType.Kind == "LIST" {
		return ast.NonNullListType(introspectionUnmarshalTypeRef(response.OfType.OfType), &ast.Position{})
	}

	// we could have a list of a type
	if response.Kind == "LIST" {
		return ast.ListType(introspectionUnmarshalTypeRef(response.OfType), &ast.Position{})
	}

	// we could have just a non null
	if response.Kind == "NON_NULL" {
		return ast.NonNullNamedType(response.OfType.Name, &ast.Position{})
	}

	// if we are looking at a named type that isn't in a list or marked non-null
	return ast.NamedType(response.Name, &ast.Position{})
}

func init() {
	directiveLocationMap = map[string]ast.DirectiveLocation{
		"QUERY":                  ast.LocationQuery,
		"MUTATION":               ast.LocationMutation,
		"SUBSCRIPTION":           ast.LocationSubscription,
		"FIELD":                  ast.LocationField,
		"FRAGMENT_DEFINITION":    ast.LocationFragmentDefinition,
		"FRAGMENT_SPREAD":        ast.LocationFragmentSpread,
		"INLINE_FRAGMENT":        ast.LocationInlineFragment,
		"SCHEMA":                 ast.LocationSchema,
		"SCALAR":                 ast.LocationScalar,
		"OBJECT":                 ast.LocationObject,
		"FIELD_DEFINITION":       ast.LocationFieldDefinition,
		"ARGUMENT_DEFINITION":    ast.LocationArgumentDefinition,
		"INTERFACE":              ast.LocationInterface,
		"UNION":                  ast.LocationUnion,
		"ENUM":                   ast.LocationEnum,
		"ENUM_VALUE":             ast.LocationEnumValue,
		"INPUT_OBJECT":           ast.LocationInputObject,
		"INPUT_FIELD_DEFINITION": ast.LocationInputFieldDefinition,
		"VARIABLE_DEFINITION":    ast.LocationVariableDefinition,
		"DIRECTIVE_DEFINITION":   ast.LocationDirectiveDefinition,
	}
}

type IntrospectionQueryResult struct {
	Schema *IntrospectionQuerySchema `json:"__schema"`
}

type IntrospectionQuerySchema struct {
	QueryType        IntrospectionQueryRootType    `json:"queryType"`
	MutationType     *IntrospectionQueryRootType   `json:"mutationType"`
	SubscriptionType *IntrospectionQueryRootType   `json:"subscriptionType"`
	Types            []IntrospectionQueryFullType  `json:"types"`
	Directives       []IntrospectionQueryDirective `json:"directives"`
}

type IntrospectionQueryDirective struct {
	Name        string                    `json:"name"`
	Description string                    `json:"description"`
	Locations   []string                  `json:"locations"`
	Args        []IntrospectionInputValue `json:"args"`
}

type IntrospectionQueryRootType struct {
	Name string `json:"name"`
}

type IntrospectionQueryFullTypeField struct {
	Name              string                    `json:"name"`
	Description       string                    `json:"description"`
	Args              []IntrospectionInputValue `json:"args"`
	Type              IntrospectionTypeRef      `json:"type"`
	IsDeprecated      bool                      `json:"isDeprecated"`
	DeprecationReason string                    `json:"deprecationReason"`
}

type IntrospectionQueryFullType struct {
	Kind          string                             `json:"kind"`
	Name          string                             `json:"name"`
	Description   string                             `json:"description"`
	InputFields   []IntrospectionInputValue          `json:"inputFields"`
	Interfaces    []IntrospectionTypeRef             `json:"interfaces"`
	PossibleTypes []IntrospectionTypeRef             `json:"possibleTypes"`
	Fields        []IntrospectionQueryFullTypeField  `json:"fields"`
	EnumValues    []IntrospectionQueryEnumDefinition `json:"enumValues"`
}

type IntrospectionQueryEnumDefinition struct {
	Name              string `json:"name"`
	Description       string `json:"description"`
	IsDeprecated      bool   `json:"isDeprecated"`
	DeprecationReason string `json:"deprecationReason"`
}

type IntrospectionInputValue struct {
	Name         string               `json:"name"`
	Description  string               `json:"description"`
	DefaultValue string               `json:"defaultValue"`
	Type         IntrospectionTypeRef `json:"type"`
}

type IntrospectionTypeRef struct {
	Kind   string                `json:"kind"`
	Name   string                `json:"name"`
	OfType *IntrospectionTypeRef `json:"ofType"`
}

// IntrospectionQuery is the query that is fired at an API to reconstruct its schema
// when the API cannot list deprecated arguments and input fields
var IntrospectionQuery = introspectionQuery("")

// introspectionQueryWithDeprecatedInputValues is the query that is fired at an API to reconstruct its schema
// when the API can list deprecated arguments and input fields. Such an API leaves them out unless asked with
// includeDeprecated, and a schema built without them rejects every query that still sends one.
var introspectionQueryWithDeprecatedInputValues = introspectionQuery("(includeDeprecated: true)")

// introspectionCapabilitiesQuery asks an API which arguments its introspection fields accept. Services that
// predate deprecated arguments and input fields reject includeDeprecated on __Type.inputFields and __Field.args.
const introspectionCapabilitiesQuery = `
	query IntrospectionCapabilities {
		type: __type(name: "__Type") { fields { name args { name } } }
		field: __type(name: "__Field") { fields { name args { name } } }
	}
`

type introspectionCapabilitiesResult struct {
	Type  *introspectionCapabilitiesType `json:"type"`
	Field *introspectionCapabilitiesType `json:"field"`
}

type introspectionCapabilitiesType struct {
	Fields []struct {
		Name string `json:"name"`
		Args []struct {
			Name string `json:"name"`
		} `json:"args"`
	} `json:"fields"`
}

// listsDeprecatedInputValues is false for an API that does not describe its introspection types,
// which then gets the query it got before APIs could deprecate arguments and input fields
func (c introspectionCapabilitiesResult) listsDeprecatedInputValues() bool {
	return c.Type.fieldAcceptsIncludeDeprecated("inputFields") && c.Field.fieldAcceptsIncludeDeprecated("args")
}

func (t *introspectionCapabilitiesType) fieldAcceptsIncludeDeprecated(fieldName string) bool {
	if t == nil {
		return false
	}
	for _, field := range t.Fields {
		if field.Name != fieldName {
			continue
		}
		for _, arg := range field.Args {
			if arg.Name == "includeDeprecated" {
				return true
			}
		}
	}
	return false
}

func introspectionQuery(inputValueArguments string) string {
	return fmt.Sprintf(`
	query IntrospectionQuery {
		__schema {
			queryType { name }
			mutationType { name }
			subscriptionType { name }
			types {
				...FullType
			}
			directives {
				name
				description
				locations
				args {
				...InputValue
				}
			}
		}
	}

	fragment FullType on __Type {
		kind
		name
		description
		fields(includeDeprecated: true) {
			name
			description
			args%[1]s {
				...InputValue
			}
			type {
				...TypeRef
			}
			isDeprecated
			deprecationReason
		}

		inputFields%[1]s {
			...InputValue
		}

		interfaces {
			...TypeRef
		}

		enumValues(includeDeprecated: true) {
			name
			description
			isDeprecated
			deprecationReason
		}
		possibleTypes {
			...TypeRef
		}
	}

	fragment InputValue on __InputValue {
		name
		description
		type { ...TypeRef }
		defaultValue
	}

	fragment TypeRef on __Type {
		kind
		name
		ofType {
			kind
			name
			ofType {
				kind
				name
				ofType {
					kind
					name
					ofType {
						kind
						name
						ofType {
							kind
							name
							ofType {
								kind
								name
								ofType {
									kind
									name
								}
							}
						}
					}
				}
			}
		}
	}
`, inputValueArguments)
}
