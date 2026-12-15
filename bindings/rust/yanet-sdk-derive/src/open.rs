//! Call views, with or without a persistent worker descriptor.

use proc_macro2::{Span, TokenStream};
use quote::{format_ident, quote, quote_spanned};
use syn::{
    Data, DeriveInput, Fields, GenericArgument, Generics, Ident, Lifetime, PathArguments, Token, Type, TypeParamBound,
    WherePredicate,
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

struct Names<'a> {
    lifetime: &'a Lifetime,
    found: bool,
    self_type: Option<Span>,
}

impl<'ast> Visit<'ast> for Names<'_> {
    fn visit_ident(&mut self, ident: &'ast Ident) {
        if ident == "Self" {
            self.self_type = Some(ident.span());
        }
    }

    fn visit_lifetime(&mut self, lifetime: &'ast Lifetime) {
        self.found |= lifetime.ident == self.lifetime.ident;
        visit::visit_lifetime(self, lifetime);
    }
}

/// Names whose meaning depends on the enclosing view.
fn names<'a>(ty: &Type, lifetime: &'a Lifetime) -> Names<'a> {
    let mut names = Names {
        lifetime,
        found: false,
        self_type: None,
    };
    names.visit_type(ty);
    names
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

/// The generic arguments of the last segment of a path type.
fn arguments(ty: &Type) -> impl Iterator<Item = &GenericArgument> {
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
}

fn type_arguments(ty: &Type) -> impl Iterator<Item = &Type> {
    arguments(ty).filter_map(|arg| match arg {
        GenericArgument::Type(ty) => Some(ty),
        _ => None,
    })
}

/// Parentheses and invisible groups around macro arguments preserve the shape.
fn ungroup(ty: &Type) -> &Type {
    match ty {
        Type::Paren(paren) => ungroup(&paren.elem),
        Type::Group(group) => ungroup(&group.elem),
        _ => ty,
    }
}

/// Infers payload bounds only where the field syntax names worker memory.
fn bound_payloads(ty: &Type, sdk: &Ident, generics: &mut Generics) {
    let ty = ungroup(ty);
    match ty {
        Type::Reference(reference) if reference.mutability.is_some() => {
            let payload = match ungroup(&reference.elem) {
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

/// A complete descriptor supplies every field. A call-only view can also
/// combine inputs prepared separately.
pub enum Derive {
    Open,
    Storage,
}

/// Maps a direct worker borrow to the shape its handle opens.
fn worker_shape(ty: &Type, call: &Lifetime, sdk: &Ident) -> syn::Result<TokenStream> {
    let ty = ungroup(ty);
    let unsupported = || {
        syn::Error::new_spanned(
            ty,
            "Storage borrows must be &'a mut T, &'a mut [T] or ChunksMut<'a, T> with the call lifetime; use Open for other views",
        )
    };
    let (lifetime, payload, shape) = match ty {
        Type::Reference(reference) if reference.mutability.is_some() => {
            let payload = ungroup(&reference.elem);
            (
                reference.lifetime.as_ref().ok_or_else(unsupported)?,
                payload,
                quote!(#payload),
            )
        }
        _ if named(ty, "ChunksMut") => {
            let mut args = arguments(ty);
            let (Some(GenericArgument::Lifetime(lt)), Some(GenericArgument::Type(payload)), None) =
                (args.next(), args.next(), args.next())
            else {
                return Err(unsupported());
            };
            (lt, payload, quote!(#sdk::Chunks<#payload>))
        }
        _ => return Err(unsupported()),
    };
    if lifetime.ident != call.ident || names(payload, call).found {
        return Err(unsupported());
    }
    Ok(shape)
}

/// Outliving the call constrains borrowing, not the persistent descriptor.
///
/// Preserve unrelated bounds, including those needed to name a field's
/// associated type. A trait parameterized by the call has no such spelling
/// outside the call.
fn storage_generics(input: &Generics, call: &Lifetime) -> syn::Result<Generics> {
    let keep = |bound: &TypeParamBound| !matches!(bound, TypeParamBound::Lifetime(lt) if lt.ident == call.ident);
    let mut layout = input.clone();
    layout.params = layout.params.into_iter().skip(1).collect();
    for ty in layout.type_params_mut() {
        ty.bounds = core::mem::take(&mut ty.bounds).into_iter().filter(keep).collect();
    }
    if let Some(clause) = &mut layout.where_clause {
        clause.predicates = core::mem::take(&mut clause.predicates)
            .into_iter()
            .filter_map(|mut predicate| {
                match &mut predicate {
                    WherePredicate::Lifetime(_) => return None,
                    WherePredicate::Type(ty) => {
                        ty.bounds = core::mem::take(&mut ty.bounds).into_iter().filter(keep).collect();
                        if ty.bounds.is_empty() {
                            return None;
                        }
                    }
                    _ => {}
                }
                Some(predicate)
            })
            .collect();
    }
    let mut names = Names {
        lifetime: call,
        found: false,
        self_type: None,
    };
    names.visit_generics(&layout);
    if names.found {
        return Err(syn::Error::new_spanned(
            input,
            "Storage cannot persist a type that depends on the call lifetime",
        ));
    }
    Ok(layout)
}

pub fn expand(input: &DeriveInput, derive: Derive) -> syn::Result<TokenStream> {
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

    if matches!(derive, Derive::Storage) && !matches!(data.fields, Fields::Named(_)) {
        return Err(syn::Error::new_spanned(&data.fields, "Storage requires named fields"));
    }
    let mut descriptors = Vec::new();
    let mut preparations = Vec::new();
    let mut inline_types = Vec::new();
    let mut stored_fields = Vec::new();
    let mut opens = Vec::new();
    let mut claims = Vec::new();
    let mut bindings = Vec::new();
    for (index, field) in data.fields.iter().enumerate() {
        let docs: Vec<_> = field.attrs.iter().filter(|attr| attr.path().is_ident("doc")).collect();
        let object: Option<Type> = field
            .attrs
            .iter()
            .find(|attr| attr.path().is_ident("object"))
            .map(|attr| attr.parse_args::<Type>())
            .transpose()?;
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
        let dependencies = names(&field.ty, call);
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
            None if dependencies.found => Some((
                quote_spanned!(span=> <#ty as #private::View>::Prepared<#p>),
                format!("What opens to {viewed}."),
            )),
            None => None,
        };
        let field_vis = &field.vis;
        let prefix = field.ident.as_ref().map(|ident| quote!(#ident:));
        if matches!(derive, Derive::Storage) {
            if let Some(span) = dependencies.self_type {
                return Err(syn::Error::new(
                    span,
                    "Self would refer to the generated descriptor instead of the view; use an explicit field type",
                ));
            }
            if handle.is_some() || matches!(ungroup(&field.ty), Type::Reference(_)) {
                let shape = worker_shape(&field.ty, call, &sdk)?;
                let doc = format!("Worker storage for {viewed}.");
                descriptors.push(quote!(#[doc = #doc] #field_vis #prefix #sdk::PerWorker<#shape>));
                preparations.push(quote!(#member: self.#member.handle(cx)));
            } else {
                let doc = format!("Inline value copied to {viewed}.");
                descriptors.push(quote!(#[doc = #doc] #field_vis #prefix #ty));
                preparations.push(quote!(#member: self.#member));
                inline_types.push(&field.ty);
            }
        }
        let (stored, value, about) = match handle {
            Some((stored, about)) => {
                if object.is_none() {
                    bound_payloads(&ty, &sdk, &mut generics);
                }
                claims.push(quote!(#private::Open::claims(&self.#member, claim);));
                (stored, quote!(unsafe { #private::Open::open(#binding) }), about)
            }
            None => {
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
        stored_fields.push(quote!(#[doc = #about] #separator #(#docs)* #field_vis #prefix #stored));
        opens.push(quote!(#prefix #value));
        bindings.push(quote!(#member: #binding));
    }
    let (impl_generics, _, where_clause) = generics.split_for_impl();

    let storage = match derive {
        Derive::Open => None,
        Derive::Storage => {
            let layout = format_ident!("{name}Storage");
            let layout_doc = format!("Persistent worker storage for [`{name}`].");
            let layout_generics = storage_generics(&input.generics, call)?;
            let (params, args, layout_where) = layout_generics.split_for_impl();
            let predicates = where_clause.into_iter().flat_map(|clause| &clause.predicates);

            // Only preparation reads the inline values from shared memory.
            Some(quote! {
                #[doc = #layout_doc]
                #[derive(#sdk::ShmLayout)]
                #[repr(C)]
                #vis struct #layout #layout_generics #layout_where {
                    #(#descriptors,)*
                }

                impl #params #layout #args #layout_where {
                    /// Selects this worker's handles and copies the inline values.
                    #[inline]
                    #vis fn prepare<#p, __YanetCx: #sdk::PrepareCx<#p>>(&#p self, cx: &__YanetCx) -> #prepared #ty_generics
                    where
                        #(#predicates,)*
                        #(#inline_types: #sdk::ShmLayout,)*
                    {
                        #prepared { #(#preparations,)* }
                    }
                }
            })
        }
    };
    let doc = format!(
        "What [`{name}`] opens from: the value a prepare step makes and its context keeps, one field per field of the view."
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

        #storage

        #[doc = #doc]
        #vis struct #prepared #stored_impl #body

        impl #view_impl_generics #private::View for #name #view_generics #view_where {
            type Prepared<#p> = #prepared #ty_generics where Self: #p;
        }

        // SAFETY: each field opens under its exclusive reborrow. Claims
        // report every worker-memory block those fields lend.
        unsafe impl #impl_generics #private::Open for #prepared #ty_generics #where_clause {
            type Opened<#a> = #name #opened_generics where Self: #a;

            #[inline(always)]
            unsafe fn open<#a>(&#a mut self) -> Self::Opened<#a> {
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
