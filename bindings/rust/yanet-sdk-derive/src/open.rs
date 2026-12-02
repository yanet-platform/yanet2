//! `#[derive(Open)]`.

use proc_macro2::{Span, TokenStream};
use quote::{format_ident, quote, quote_spanned};
use syn::{
    Data, DeriveInput, Fields, Ident, Lifetime, Type,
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

/// Whether a type is an `Option`, by the last segment of its path.
fn optional(ty: &Type) -> bool {
    match ty {
        Type::Path(path) if path.qself.is_none() => {
            path.path.segments.last().is_some_and(|last| last.ident == "Option")
        }
        _ => false,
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

    // The prepared value has the view's parameters, its own lifetime in place
    // of the call's, which every type parameter outlives.
    let mut generics = input.generics.clone();
    Rename { from: call, to: &p }.visit_generics_mut(&mut generics);
    let outlives: Vec<syn::WherePredicate> = generics
        .type_params()
        .map(|param| {
            let ident = &param.ident;
            syn::parse_quote!(#ident: #p)
        })
        .collect();
    generics.make_where_clause().predicates.extend(outlives);
    let (impl_generics, ty_generics, where_clause) = generics.split_for_impl();
    let mut opened = input.generics.clone();
    Rename { from: call, to: &a }.visit_generics_mut(&mut opened);
    let (_, opened_generics, _) = opened.split_for_impl();
    let (view_impl_generics, view_generics, view_where) = input.generics.split_for_impl();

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
        let (stored, value, about) = match handle {
            Some((stored, about)) => {
                claims.push(quote!(#private::Open::claims(&self.#member, claim);));
                (stored, quote!(unsafe { #private::Open::open(#binding) }), about)
            }
            None => (
                quote!(#ty),
                quote_spanned!(span=> *#binding),
                format!("Copied to {viewed} at each call."),
            ),
        };
        let separator = (!docs.is_empty()).then(|| quote!(#[doc = ""]));
        let field_vis = &field.vis;
        let prefix = field.ident.as_ref().map(|ident| quote!(#ident:));
        stored_fields.push(quote!(#[doc = #about] #separator #(#docs)* #field_vis #prefix #stored));
        opens.push(quote!(#prefix #value));
        bindings.push(quote!(#member: #binding));
    }

    let doc = format!(
        "What [`{name}`] opens from: the value a prepare step makes and its context keeps, generated by \
         `#[derive(Open)]`, one field per field of the view."
    );
    let (body, construct) = match &data.fields {
        Fields::Named(_) => (
            quote!(#where_clause { #(#stored_fields,)* }),
            quote!(#name { #(#opens,)* }),
        ),
        _ => (
            quote!(( #(#stored_fields,)* ) #where_clause;),
            quote!(#name( #(#opens,)* )),
        ),
    };

    Ok(quote! {
        #[allow(non_snake_case)]
        extern crate yanet_sdk as #sdk;

        #[doc = #doc]
        #vis struct #prepared #impl_generics #body

        impl #view_impl_generics #private::View for #name #view_generics #view_where {
            type Prepared<#p> = #prepared #ty_generics where Self: #p;
        }

        // SAFETY: the value lends what its handles lend, each claimed through
        // its own implementation, and copies its other fields; the view
        // borrows the value for the call.
        unsafe impl #impl_generics #private::Open for #prepared #ty_generics #where_clause {
            type Opened<#a> = #name #opened_generics where Self: #a;

            #[inline(always)]
            unsafe fn open<#a>(&#a mut self) -> Self::Opened<#a> {
                let Self { #(#bindings,)* } = self;
                #construct
            }

            #[inline(always)]
            fn claims(&self, claim: &mut dyn ::core::ops::FnMut(usize, usize)) {
                #(#claims)*
            }
        }
    })
}
