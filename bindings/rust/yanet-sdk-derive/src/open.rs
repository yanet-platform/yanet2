//! `#[derive(Open)]`.

use proc_macro2::{Span, TokenStream};
use quote::{format_ident, quote, quote_spanned};
use syn::{
    Data, DeriveInput, Fields, GenericArgument, Generics, Ident, Lifetime, PathArguments, Token, Type, WherePredicate,
    parse::Parse,
    spanned::Spanned,
    visit::{self, Visit},
    visit_mut::VisitMut,
};

/// Renames one lifetime in what it visits.
struct Rename<'a> {
    from: &'a Lifetime,
    to: &'a Lifetime,
}

impl VisitMut for Rename<'_> {
    fn visit_lifetime_mut(&mut self, lifetime: &mut Lifetime) {
        if lifetime.ident == self.from.ident {
            *lifetime = self.to.clone();
        }
    }
}

/// Whether a type names the lifetime.
fn names(ty: &Type, lifetime: &Lifetime) -> bool {
    struct Names<'a> {
        lifetime: &'a Lifetime,
        found: bool,
    }
    impl<'ast> Visit<'ast> for Names<'_> {
        fn visit_lifetime(&mut self, lifetime: &'ast Lifetime) {
            self.found |= lifetime.ident == self.lifetime.ident;
            visit::visit_lifetime(self, lifetime);
        }
    }
    let mut names = Names { lifetime, found: false };
    names.visit_type(ty);
    names.found
}

/// Whether a type is a path whose last segment has the name.
fn named(ty: &Type, name: &str) -> bool {
    match ty {
        Type::Path(path) if path.qself.is_none() => path.path.segments.last().is_some_and(|last| last.ident == name),
        _ => false,
    }
}

/// Whether a type is an `Option`, by the last segment of its path.
fn optional(ty: &Type) -> bool {
    named(ty, "Option")
}

/// The type arguments of the last segment of a path type.
fn type_arguments(ty: &Type) -> impl Iterator<Item = &Type> {
    let arguments = match ty {
        Type::Path(path) => path.path.segments.last().map(|last| &last.arguments),
        _ => None,
    };
    arguments
        .into_iter()
        .filter_map(|arguments| match arguments {
            PathArguments::AngleBracketed(args) => Some(args.args.iter()),
            _ => None,
        })
        .flatten()
        .filter_map(|arg| match arg {
            GenericArgument::Type(ty) => Some(ty),
            _ => None,
        })
}

/// Infers payload bounds only where the field syntax names worker memory.
fn bound_payloads(ty: &Type, sdk: &Ident, generics: &mut Generics) {
    match ty {
        Type::Reference(reference) if reference.mutability.is_some() => {
            let payload = match &*reference.elem {
                Type::Slice(slice) => &*slice.elem,
                payload => payload,
            };
            generics
                .make_where_clause()
                .predicates
                .push(syn::parse_quote!(#payload: ::core::marker::Copy + #sdk::ShmLayout));
        }
        Type::Array(array) => bound_payloads(&array.elem, sdk, generics),
        Type::Tuple(tuple) => {
            for elem in &tuple.elems {
                bound_payloads(elem, sdk, generics);
            }
        }
        Type::Paren(paren) => bound_payloads(&paren.elem, sdk, generics),
        Type::Group(group) => bound_payloads(&group.elem, sdk, generics),
        Type::Path(_) if optional(ty) => {
            for ty in type_arguments(ty) {
                bound_payloads(ty, sdk, generics);
            }
        }
        // Chunks of worker values, which bind their values as a region does.
        Type::Path(_) if named(ty, "ChunksMut") => {
            for payload in type_arguments(ty) {
                generics
                    .make_where_clause()
                    .predicates
                    .push(syn::parse_quote!(#payload: ::core::marker::Copy + #sdk::ShmLayout));
            }
        }
        _ => {}
    }
}

pub fn expand(input: &DeriveInput) -> syn::Result<TokenStream> {
    let name = &input.ident;
    let Data::Struct(data) = &input.data else {
        return Err(syn::Error::new(name.span(), "Open can only be derived for a struct"));
    };
    let mut lifetimes = input.generics.lifetimes();
    let (Some(call), None) = (lifetimes.next(), lifetimes.next()) else {
        return Err(syn::Error::new(
            input.generics.span(),
            "Open requires one lifetime: that of the handler's call the view lives for",
        ));
    };
    let call = &call.lifetime;
    let sdk = Ident::new(&format!("__yanet_sdk_open_for_{name}"), Span::mixed_site());
    let private = quote!(#sdk::__private);
    let prepared = format_ident!("{}Prepared", name);
    let vis = &input.vis;
    let p = Lifetime::new("'__p", Span::mixed_site());
    let a = Lifetime::new("'__a", Span::mixed_site());

    // Describing the prepared fields needs no opening bounds. Keep those on
    // the implementations, so generic views remain ordinary data types.
    let mut stored_generics = input.generics.clone();
    Rename { from: call, to: &p }.visit_generics_mut(&mut stored_generics);
    let (stored_impl, ty_generics, stored_where) = stored_generics.split_for_impl();
    let mut generics = stored_generics.clone();
    let outlives: Vec<WherePredicate> = generics
        .type_params()
        .map(|param| {
            let ident = &param.ident;
            syn::parse_quote!(#ident: #p)
        })
        .collect();
    generics.make_where_clause().predicates.extend(outlives);
    for attr in input.attrs.iter().filter(|attr| attr.path().is_ident("open")) {
        attr.parse_nested_meta(|meta| {
            if !meta.path.is_ident("bound") {
                return Err(meta.error("Open supports only #[open(bound(...))]"));
            }
            let content;
            syn::parenthesized!(content in meta.input);
            let mut predicates = content.parse_terminated(WherePredicate::parse, Token![,])?;
            for predicate in &mut predicates {
                Rename { from: call, to: &p }.visit_where_predicate_mut(predicate);
            }
            generics.make_where_clause().predicates.extend(predicates);
            Ok(())
        })?;
    }
    let mut opened = input.generics.clone();
    Rename { from: call, to: &a }.visit_generics_mut(&mut opened);
    let (_, opened_generics, _) = opened.split_for_impl();
    let (view_impl_generics, view_generics, view_where) = input.generics.split_for_impl();

    let mut stored_fields = Vec::new();
    let mut opens = Vec::new();
    let mut claims = Vec::new();
    let mut bindings = Vec::new();
    let mut lends = Vec::new();
    for (index, field) in data.fields.iter().enumerate() {
        let docs: Vec<_> = field.attrs.iter().filter(|attr| attr.path().is_ident("doc")).collect();
        let object: Option<Type> = field
            .attrs
            .iter()
            .find(|attr| attr.path().is_ident("object"))
            .map(|attr| attr.parse_args::<Type>())
            .transpose()?;
        let owned = field.attrs.iter().find(|attr| attr.path().is_ident("owned"));
        if let Some(owned) = owned {
            owned.meta.require_path_only()?;
            if object.is_some() {
                return Err(syn::Error::new(
                    owned.span(),
                    "#[owned] keeps a value, #[object(...)] a linked object: a field takes one",
                ));
            }
        }
        let mut ty = field.ty.clone();
        Rename { from: call, to: &p }.visit_type_mut(&mut ty);
        let span = field.ty.span();
        let binding = Ident::new(&format!("__field_{index}"), Span::mixed_site());
        let member = match &field.ident {
            Some(ident) => quote!(#ident),
            None => {
                let index = syn::Index::from(index);
                quote!(#index)
            }
        };
        let viewed = match &field.ident {
            Some(ident) => format!("`{name}::{ident}`"),
            None => format!("`{name}.{index}`"),
        };
        // A value the prepared value owns is kept in it and opens to a
        // reference to it, by an ordinary reborrow to the field's type, so
        // the compiler checks, at the field, that the value's lifetime may
        // shorten to the call's. It claims nothing.
        let kept = match (owned, &field.ty, &ty) {
            (None, ..) => None,
            (Some(_), Type::Reference(reference), Type::Reference(stored))
                if reference.mutability.is_none()
                    && reference
                        .lifetime
                        .as_ref()
                        .is_some_and(|lifetime| lifetime.ident == call.ident) =>
            {
                let kept = &stored.elem;
                let mut lent = field.ty.clone();
                Rename { from: call, to: &a }.visit_type_mut(&mut lent);
                lends.push(quote_spanned!(span=> let #binding: #lent = &self.#member;));
                Some((
                    quote!(#kept),
                    quote!(#binding),
                    format!("Kept here, and lent to {viewed} at each call."),
                ))
            }
            (Some(_), ..) => {
                return Err(syn::Error::new(
                    span,
                    "#[owned] keeps the value of a field of the call's shared reference, `&'cx T`",
                ));
            }
        };
        // A linked object is kept by its handle, an optional one by an
        // optional handle, a type of the call by what opens to it, and any
        // other value as it is, copied at each open.
        let handle = match &object {
            Some(object) => {
                let handle = quote_spanned!(span=> #private::ObjectRef<#p, #object>);
                let handle = if optional(&field.ty) {
                    quote_spanned!(span=> ::core::option::Option<#handle>)
                } else {
                    handle
                };
                Some((
                    handle,
                    format!("The handle on the linked object that opens to {viewed}."),
                ))
            }
            None if names(&field.ty, call) => Some((
                quote_spanned!(span=> <#ty as #private::View>::Prepared<#p>),
                format!("What opens to {viewed}."),
            )),
            None => None,
        };
        let (stored, value, about) = match (kept, handle) {
            (Some(kept), _) => kept,
            (None, Some((stored, about))) => {
                if object.is_none() {
                    bound_payloads(&ty, &sdk, &mut generics);
                }
                claims.push(quote!(#private::Open::claims(&self.#member, claim);));
                (stored, quote!(unsafe { #private::Open::open(#binding) }), about)
            }
            (None, None) => {
                let bound: WherePredicate = syn::parse_quote!(#ty: ::core::marker::Copy);
                generics.make_where_clause().predicates.push(bound);
                (
                    quote!(#ty),
                    quote_spanned!(span=> *#binding),
                    format!("Copied to {viewed} at each call."),
                )
            }
        };
        let separator = (!docs.is_empty()).then(|| quote!(#[doc = ""]));
        let field_vis = &field.vis;
        let prefix = field.ident.as_ref().map(|ident| quote!(#ident:));
        stored_fields.push(quote!(#[doc = #about] #separator #(#docs)* #field_vis #prefix #stored));
        opens.push(quote!(#prefix #value));
        bindings.push(match owned {
            Some(_) => quote!(#member: _),
            None => quote!(#member: #binding),
        });
    }
    let (impl_generics, _, where_clause) = generics.split_for_impl();

    let doc = format!(
        "What [`{name}`] opens from: the value a prepare step makes and its context keeps, generated by \
         `#[derive(Open)]`, one field per field of the view."
    );
    let (body, construct) = match &data.fields {
        Fields::Named(_) => (
            quote!(#stored_where { #(#stored_fields,)* }),
            quote!(#name { #(#opens,)* }),
        ),
        _ => (
            quote!(( #(#stored_fields,)* ) #stored_where;),
            quote!(#name( #(#opens,)* )),
        ),
    };

    Ok(quote! {
        #[allow(non_snake_case)]
        extern crate yanet_sdk as #sdk;

        #[doc = #doc]
        #vis struct #prepared #stored_impl #body

        impl #view_impl_generics #private::View for #name #view_generics #view_where {
            type Prepared<#p> = #prepared #ty_generics where Self: #p;
        }

        // SAFETY: each field but an owned one opens under its exclusive
        // reborrow. Claims report every worker-memory block those fields
        // lend. An owned field lends its value shared, claiming nothing: through a shared
        // reference no handle in the value opens, as opening takes
        // `&mut self`, nor reaches its blocks, which no handle lends through
        // `&self`.
        unsafe impl #impl_generics #private::Open for #prepared #ty_generics #where_clause {
            type Opened<#a> = #name #opened_generics where Self: #a;

            #[inline(always)]
            unsafe fn open<#a>(&#a mut self) -> Self::Opened<#a> {
                #(#lends)*
                let #prepared { #(#bindings,)* } = self;
                #construct
            }

            #[inline(always)]
            fn claims(&self, claim: &mut dyn ::core::ops::FnMut(usize, usize)) {
                #(#claims)*
            }
        }
    })
}
